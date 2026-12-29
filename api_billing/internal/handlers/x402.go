//nolint:govet,errcheck,nilerr // Protocol validation returns structured failures; reconciliation marker writes may be best-effort.
package handlers

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"slices"
	"strings"
	"sync"
	"time"

	"frameworks/api_billing/internal/appconfig"
	"frameworks/api_billing/internal/billingevents"
	"frameworks/api_billing/internal/database/purserdb"
	"frameworks/api_billing/internal/fx"
	billingtax "frameworks/api_billing/internal/tax"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/billing"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/countries"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/geoip"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/tenantstate"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"golang.org/x/crypto/sha3"
)

var x402AuthorizationConflicts = promauto.NewCounter(prometheus.CounterOpts{
	Name: "purser_x402_authorization_conflicts_total",
	Help: "Attempts to reuse an x402 authorization identity with a different tenant, amount, or payload",
})

var x402Underpayments = promauto.NewCounter(prometheus.CounterOpts{
	Name: "purser_x402_underpayments_total", Help: "x402 payments refused below their quoted amount",
})

var x402Overpayments = promauto.NewCounter(prometheus.CounterOpts{
	Name: "purser_x402_overpayments_total", Help: "x402 payments refused above their quoted amount",
})

const (
	defaultX402TopupUSDCents = int64(500)
	maximumX402TopupUSDCents = int64(10_000)
	x402ReceiptPollInterval  = 500 * time.Millisecond
)

const x402SettlementValidityMargin = 6 * time.Second

// CryptoTopupTaxPolicyRef identifies the immutable VAT-at-confirmed-top-up policy recorded on crypto documents.
const CryptoTopupTaxPolicyRef = billing.CurrentCryptoTopupTaxPolicy
const legacyCryptoTopupTaxPolicyRef = billing.LegacyCryptoTopupTaxPolicy

var errX402TransactionReverted = errors.New("x402 transaction reverted on-chain")

// X402Handler handles x402 payment verification and settlement
// Supports multiple networks (Base, Arbitrum) for x402 settlement
type X402Handler struct {
	db                    *sql.DB
	taxDB                 purserdb.DBTX
	logger                logging.Logger
	hdwallet              *HDWallet
	rpc                   *RPCClient
	chains                chainVerifier
	gasWalletPrivKey      string // Single privkey = same address on all EVM chains
	gasWalletAddress      string // Derived from privkey
	includeTestnets       bool   // Whether to accept testnet payments
	topupUSDCents         int64  // Minimum USD amount of a durable quote
	facilitatorProvider   string
	facilitator           x402FacilitatorClient
	facilitatorConfigErr  error
	facilitatorMu         sync.Mutex
	facilitatorReadyUntil time.Time
	facilitatorKinds      map[string]bool
	tenants               *tenantstate.Guard

	// Supplier info for invoicing (required)
	supplierName         string
	supplierAddress      string
	supplierVAT          string
	supplierRegistration string
	supplierCountry      string
	countryFromIP        func(string) string
	// geoipReader resolves the payer country for crypto invoices. Nil leaves
	// the IP country unknown.
	geoipReader *geoip.Reader

	// Commodore client for cache invalidation after balance changes
	commodoreClient CommodoreClient
}

// ErrTenantMayNotSettle marks a settlement that was not started because an
// operator suspended the tenant or its state could not be read. The wrapped
// gRPC status says which.
var ErrTenantMayNotSettle = errors.New("x402 settlement not started")

// SetTenantStates wires the operator-suspension check of new settlements.
// Without it SettlePayment starts none.
func (h *X402Handler) SetTenantStates(tenants *tenantstate.Guard) {
	h.tenants = tenants
}

// NewX402Handler creates a new x402 payment handler
func NewX402Handler(database *sql.DB, log logging.Logger, hdwallet *HDWallet, rpc *RPCClient, commodoreClient CommodoreClient, geoipReader *geoip.Reader) *X402Handler {
	rt := appconfig.Runtime()
	privKey := rt.X402GasWalletPrivkey
	gasAddr := rt.X402GasWalletAddress
	includeTestnets := rt.X402IncludeTestnets
	topupUSDCents := int64(rt.X402TopupUSDCents)
	if topupUSDCents <= 0 || topupUSDCents > maximumX402TopupUSDCents {
		log.WithFields(logging.Fields{
			"configured_cents": topupUSDCents,
			"default_cents":    defaultX402TopupUSDCents,
		}).Warn("Invalid X402_TOPUP_USD_CENTS; using safe default")
		topupUSDCents = defaultX402TopupUSDCents
	}

	// If address not provided but privkey is, derive it
	if gasAddr == "" && privKey != "" {
		addr, err := deriveAddressFromPrivKey(privKey)
		if err == nil {
			gasAddr = addr
		}
	}

	// Supplier info is optional - only needed for simplified invoicing
	supplierName := rt.SupplierName
	supplierAddress := rt.SupplierAddress
	supplierVAT := rt.SupplierVATNumber
	supplierRegistration := rt.SupplierRegistrationNumber
	supplierCountry := countries.Normalize(rt.SupplierCountry)
	if supplierName == "" || supplierAddress == "" || supplierVAT == "" || supplierRegistration == "" || len(supplierCountry) != 2 {
		log.Warn("x402 supplier info incomplete - crypto invoicing disabled (set SUPPLIER_NAME, SUPPLIER_ADDRESS, SUPPLIER_VAT_NUMBER, SUPPLIER_REGISTRATION_NUMBER, SUPPLIER_COUNTRY)")
	}
	facilitatorProvider, facilitator, facilitatorErr := newX402FacilitatorFromConfig(rt)
	if facilitatorErr != nil {
		log.WithError(facilitatorErr).Warn("x402 facilitator is not ready")
	}

	return &X402Handler{
		db:                   database,
		logger:               log,
		hdwallet:             hdwallet,
		rpc:                  rpc,
		gasWalletPrivKey:     privKey,
		gasWalletAddress:     gasAddr,
		includeTestnets:      includeTestnets,
		topupUSDCents:        topupUSDCents,
		facilitatorProvider:  facilitatorProvider,
		facilitator:          facilitator,
		facilitatorConfigErr: facilitatorErr,
		supplierName:         supplierName,
		supplierAddress:      supplierAddress,
		supplierVAT:          supplierVAT,
		supplierRegistration: supplierRegistration,
		supplierCountry:      supplierCountry,
		geoipReader:          geoipReader,
		commodoreClient:      commodoreClient,
	}
}

// deriveAddressFromPrivKey derives the Ethereum address from a private key
func deriveAddressFromPrivKey(privKeyHex string) (string, error) {
	privKeyHex = strings.TrimPrefix(privKeyHex, "0x")
	privKey, err := crypto.HexToECDSA(privKeyHex)
	if err != nil {
		return "", err
	}
	return strings.ToLower(crypto.PubkeyToAddress(privKey.PublicKey).Hex()), nil
}

// getNetworkConfig returns the network config for a given network name
func (h *X402Handler) getNetworkConfig(network string) (NetworkConfig, error) {
	cfg, ok := Networks[network]
	if !ok {
		return NetworkConfig{}, fmt.Errorf("unsupported network: %s", network)
	}
	if !cfg.X402Enabled {
		return NetworkConfig{}, fmt.Errorf("x402 not enabled on network: %s", network)
	}
	if cfg.IsTestnet && !h.includeTestnets {
		return NetworkConfig{}, fmt.Errorf("testnet payments disabled: %s", network)
	}
	if cfg.IsTestnet && appconfig.Runtime().IsProduction() {
		return NetworkConfig{}, fmt.Errorf("testnet payments are forbidden in production: %s", network)
	}
	return cfg, nil
}

// GetSupportedNetworks returns all networks available for x402 payments
func (h *X402Handler) GetSupportedNetworks() []NetworkConfig {
	networks := X402Networks(h.includeTestnets)
	if !appconfig.Runtime().IsProduction() {
		return networks
	}
	mainnets := networks[:0]
	for _, network := range networks {
		if !network.IsTestnet {
			mainnets = append(mainnets, network)
		}
	}
	return mainnets
}

// Readiness validates everything new x402 payments depend on, on every network
// they are offered on. It is the operator's report; whether one payment can be
// taken depends on its own network only, see PaymentReadiness and ReadyNetworks.
// Reconciliation remains independent so an operator can disable or repair
// creation without abandoning already-submitted transactions.
func (h *X402Handler) Readiness(ctx context.Context) error {
	missing := h.missingConfiguration(ctx)
	networks, err := h.GetAdvertisableX402Networks(ctx)
	if err != nil {
		missing = append(missing, "reachable facilitator with v2 exact support")
	}
	if len(networks) == 0 {
		missing = append(missing, "supported settlement network")
	}
	for _, network := range networks {
		missing = append(missing, h.missingOnNetwork(ctx, network)...)
	}
	return x402NotReady(missing)
}

// PaymentReadiness validates what a payment depends on: the general
// configuration and the network of its accepted requirements, which its quote is
// bound to. A network that is not on offer is not ready. A payment without
// accepted requirements names no network; verification refuses it.
func (h *X402Handler) PaymentReadiness(ctx context.Context, accepted *X402AcceptedRequirements) error {
	missing := h.missingConfiguration(ctx)
	networks, err := h.GetAdvertisableX402Networks(ctx)
	if err != nil {
		missing = append(missing, "reachable facilitator with v2 exact support")
	}
	if accepted == nil || err != nil {
		return x402NotReady(missing)
	}
	offered := slices.IndexFunc(networks, func(network NetworkConfig) bool {
		caip2, networkErr := x402CAIP2Network(network)
		return networkErr == nil && caip2 == accepted.Network
	})
	if offered < 0 {
		return x402NotReady(append(missing, fmt.Sprintf("settlement on network %q", accepted.Network)))
	}
	return x402NotReady(append(missing, h.missingOnNetwork(ctx, networks[offered])...))
}

// ReadyNetworks returns the networks that can take a new payment now. It fails
// when there is none, with what each of them lacks.
func (h *X402Handler) ReadyNetworks(ctx context.Context) ([]NetworkConfig, error) {
	missing := h.missingConfiguration(ctx)
	networks, err := h.GetAdvertisableX402Networks(ctx)
	if err != nil {
		missing = append(missing, "reachable facilitator with v2 exact support")
	}
	if len(missing) > 0 {
		return nil, x402NotReady(missing)
	}
	var ready []NetworkConfig
	for _, network := range networks {
		lacks := h.missingOnNetwork(ctx, network)
		if len(lacks) == 0 {
			ready = append(ready, network)
			continue
		}
		h.logger.WithError(x402NotReady(lacks)).WithField("network", network.Name).Warn("x402 payments are not offered on a network that cannot settle them")
		missing = append(missing, lacks...)
	}
	if len(ready) == 0 {
		return nil, x402NotReady(append(missing, "supported settlement network"))
	}
	return ready, nil
}

func x402NotReady(missing []string) error {
	if len(missing) == 0 {
		return nil
	}
	return fmt.Errorf("x402 not ready: %s", strings.Join(missing, ", "))
}

func (h *X402Handler) missingConfiguration(ctx context.Context) []string {
	var missing []string
	if h.facilitatorProvider == "self" {
		if strings.TrimSpace(h.gasWalletPrivKey) == "" {
			missing = append(missing, "X402_GAS_WALLET_PRIVKEY")
		} else if derived, err := deriveAddressFromPrivKey(h.gasWalletPrivKey); err != nil {
			missing = append(missing, "valid X402_GAS_WALLET_PRIVKEY")
		} else if h.gasWalletAddress == "" || !strings.EqualFold(derived, h.gasWalletAddress) {
			missing = append(missing, "X402_GAS_WALLET_ADDRESS matching private key")
		}
	} else if h.facilitatorConfigErr != nil || h.facilitator == nil {
		missing = append(missing, "official x402 facilitator configuration")
	}
	if _, err := h.getXpub(ctx); err != nil {
		missing = append(missing, "initialized HD wallet xpub")
	}
	if h.supplierName == "" || h.supplierAddress == "" || h.supplierVAT == "" || h.supplierRegistration == "" || len(h.supplierCountry) != 2 {
		missing = append(missing, "supplier invoice configuration")
	}
	return missing
}

func (h *X402Handler) missingOnNetwork(ctx context.Context, network NetworkConfig) []string {
	var missing []string
	if network.GetRPCEndpointWithDefault() == "" {
		missing = append(missing, network.RPCEndpointEnv)
	}
	if h.facilitatorProvider == "self" {
		if err := ValidateGasRunway(ctx, h.rpc, network, h.gasWalletAddress, 150_000); err != nil {
			missing = append(missing, err.Error())
		}
	}
	if appconfig.Runtime().IsProduction() {
		if err := ValidateCryptoCustodyNetwork(ctx, h.rpc, network, "USDC"); err != nil {
			missing = append(missing, err.Error())
		}
	}
	return missing
}

// PlatformX402Index is retained for legacy recovery of payments created before
// tenant-bound x402 addresses. New requirements never advertise this address.
const PlatformX402Index = uint32(0)

// GetPlatformX402Address returns the platform-wide x402 payTo address (HD index 0).
// This is used for all x402 payments regardless of tenant.
// Callers identify the payer from the authorization signature, not the address.
func (h *X402Handler) GetPlatformX402Address(ctx context.Context) (string, error) {
	xpub, err := h.getXpub(ctx)
	if err != nil {
		return "", err
	}
	addr, err := DeriveAddressFromXpub(xpub, PlatformX402Index)
	if err != nil {
		return "", fmt.Errorf("failed to derive platform x402 address: %w", err)
	}
	return strings.ToLower(addr), nil
}

// GetTenantDepositAddress returns the stable per-tenant receiving address used
// by x402. These use HD indexes 1+ (index 0 is legacy platform recovery only).
func (h *X402Handler) GetTenantDepositAddress(ctx context.Context, tenantID string) (address string, derivationIndex int32, newlyCreated bool, err error) {
	// A replay re-reads the tenant row and re-runs the next_index UPDATE inside
	// the new transaction, so an aborted attempt neither skips nor reuses an
	// HD derivation index.
	err = database.WithRetryablePostgresTx(ctx, h.db, nil, func(tx *sql.Tx) error {
		address, derivationIndex, newlyCreated = "", 0, false

		// First check if tenant already has a deposit address index
		queries := purserdb.New(tx)
		existing, err := queries.LockTenantX402Address(ctx, tenantID)

		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("failed to check existing deposit address: %w", err)
		}

		existingIndex, existingXpub := existing.X402AddressIndex, existing.X402AddressXpub
		if existingIndex.Valid && existingIndex.Int32 > 0 {
			// Derive address from existing index (must be > 0, index 0 is platform)
			if !existingXpub.Valid || strings.TrimSpace(existingXpub.String) == "" {
				return fmt.Errorf("tenant x402 address is missing its derivation xpub")
			}
			addr, addrErr := DeriveAddressFromXpub(existingXpub.String, uint32(existingIndex.Int32))
			if addrErr != nil {
				return fmt.Errorf("failed to derive address: %w", addrErr)
			}
			if inventoryErr := h.ensureX402CustodyInventoryTx(ctx, tx, tenantID, strings.ToLower(addr), existingIndex.Int32, existingXpub.String); inventoryErr != nil {
				return inventoryErr
			}
			address, derivationIndex = strings.ToLower(addr), existingIndex.Int32
			return nil
		}

		// Create new address - get next derivation index atomically
		// The HD wallet starts at index 1 (index 0 is reserved for platform x402)
		index, xpub, err := h.hdwallet.GetNextNonZeroDerivationIndexTx(ctx, tx)
		if err != nil {
			return fmt.Errorf("failed to get derivation index: %w", err)
		}

		newAddress, err := DeriveAddressFromXpub(xpub, index)
		if err != nil {
			return fmt.Errorf("failed to derive address: %w", err)
		}
		newAddress = strings.ToLower(newAddress)

		// Store the index on the tenant subscription
		rowsAffected, err := queries.AssignTenantX402Address(ctx, purserdb.AssignTenantX402AddressParams{
			AddressIndex: sql.NullInt32{Int32: int32(index), Valid: true}, AddressXpub: sql.NullString{String: xpub, Valid: true}, TenantID: tenantID,
		})

		if err != nil {
			return fmt.Errorf("failed to store deposit address index: %w", err)
		}
		if rowsAffected != 1 {
			return fmt.Errorf("tenant subscription not found for address allocation")
		}
		if inventoryErr := h.ensureX402CustodyInventoryTx(ctx, tx, tenantID, newAddress, int32(index), xpub); inventoryErr != nil {
			return inventoryErr
		}
		address, derivationIndex, newlyCreated = newAddress, int32(index), true
		return nil
	})
	if err != nil {
		return "", 0, false, err
	}

	if newlyCreated {
		h.logger.WithFields(logging.Fields{
			"tenant_id":        tenantID,
			"address":          address,
			"derivation_index": derivationIndex,
		}).Info("Created deposit address for tenant")
	}

	return address, derivationIndex, newlyCreated, nil
}

func (h *X402Handler) ensureX402CustodyInventoryTx(ctx context.Context, tx *sql.Tx, tenantID, address string, derivationIndex int32, derivationXpub string) error {
	for _, network := range X402Networks(appconfig.Runtime().X402IncludeTestnets) {
		if err := purserdb.New(tx).UpsertX402CustodyAddress(ctx, purserdb.UpsertX402CustodyAddressParams{
			TenantID: tenantID, Network: network.Name, Address: address,
			DerivationIndex: derivationIndex, DerivationXpub: derivationXpub,
		}); err != nil {
			return fmt.Errorf("register x402 custody address for %s: %w", network.Name, err)
		}
	}
	return nil
}

// GetOrCreateTenantX402Address returns the stable tenant-bound x402 payTo.
func (h *X402Handler) GetOrCreateTenantX402Address(ctx context.Context, tenantID string) (address string, derivationIndex int32, newlyCreated bool, err error) {
	return h.GetTenantDepositAddress(ctx, tenantID)
}

// getXpub retrieves the stored extended public key
func (h *X402Handler) getXpub(ctx context.Context) (string, error) {
	xpub, err := purserdb.New(h.db).GetHDWalletXpub(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("hd_wallet_state not initialized")
	}
	if err != nil {
		return "", err
	}
	return xpub, nil
}

// VerifyPayment verifies an x402 payment payload without settling it.
// Checks:
// 1. Network is supported for x402
// 2. EIP-712 signature validity (ecrecover)
// 3. Payer has sufficient USDC balance (if value > 0)
// 4. Nonce has not been used (if value > 0)
// 5. validAfter <= now <= validBefore
// 6. 'to' matches the tenant-bound payTo address
func (h *X402Handler) VerifyPayment(ctx context.Context, tenantID string, payload *X402PaymentPayload, clientIP string) (*VerifyResult, error) {
	if payload == nil || payload.Payload == nil || payload.Payload.Authorization == nil {
		return &VerifyResult{Valid: false, Error: "invalid payload structure"}, nil
	}
	if payload.X402Version != 1 && payload.X402Version != 2 {
		return &VerifyResult{Valid: false, Error: "unsupported x402 version"}, nil
	}
	if payload.X402Version == 2 && payload.Accepted == nil {
		return &VerifyResult{Valid: false, Error: "accepted requirements are required"}, nil
	}
	if payload.Scheme != "exact" {
		return &VerifyResult{Valid: false, Error: "unsupported x402 scheme"}, nil
	}

	auth := payload.Payload.Authorization
	if tenantID == "" {
		return &VerifyResult{Valid: false, Error: "tenant-bound payment target required"}, nil
	}

	// The credited EUR amount, payTo, and tax treatment are fixed by a durable
	// tenant-bound quote. A payload without one has no ledger amount to credit.
	if payload.X402Version != 2 {
		return &VerifyResult{Valid: false, Error: "x402 payment quote required"}, nil
	}

	// A retry of a payment that is already being settled or was settled is valid
	// whatever its quote, its nonce and the payer's balance look like by now;
	// SettlePayment answers it from the record.
	if earlier, err := h.verifiedEarlier(ctx, tenantID, payload); earlier != nil || err != nil {
		return earlier, err
	}

	quote, network, err := h.validateV2Quote(ctx, tenantID, payload)
	if err != nil {
		return &VerifyResult{Valid: false, Error: err.Error()}, nil
	}
	facilitatorPayer, err := h.verifyWithFacilitator(ctx, payload, quote)
	if err != nil {
		return &VerifyResult{Valid: false, Error: err.Error()}, nil
	}

	// Check 'to' matches this tenant's stable receiving address.
	if !strings.EqualFold(auth.To, quote.PayTo) {
		return &VerifyResult{Valid: false, Error: "invalid payTo address"}, nil
	}

	// Parse amount (USDC has 6 decimals)
	amountBig, err := parseUint256String(auth.Value)
	if err != nil {
		return &VerifyResult{Valid: false, Error: "invalid amount format"}, nil
	}

	// Convert to USD cents (USDC 6 decimals → cents)
	// 1 USDC = 100 cents = 1_000_000 base units
	// So: usd_cents = amount_base_units / 10_000
	centsDivisor := big.NewInt(10_000)
	if new(big.Int).Mod(amountBig, centsDivisor).Sign() != 0 {
		return &VerifyResult{Valid: false, Error: "amount must be in cent increments (multiple of 10000 base units)"}, nil
	}
	if amountBig.Sign() == 0 {
		return &VerifyResult{Valid: false, Error: "zero-value authorizations are not payments"}, nil
	}
	requiredBaseUnits, parsed := new(big.Int).SetString(quote.AmountAtomic, 10)
	if !parsed {
		return &VerifyResult{Valid: false, Error: "payment amount does not match quote"}, nil
	}
	if cmp := amountBig.Cmp(requiredBaseUnits); cmp != 0 {
		if cmp < 0 {
			x402Underpayments.Inc()
		} else {
			x402Overpayments.Inc()
		}
		return &VerifyResult{Valid: false, Error: "payment amount does not match quote"}, nil
	}

	// Check time bounds
	now := time.Now().Unix()
	nowBig := big.NewInt(now)
	validAfter, err := parseUint256String(auth.ValidAfter)
	if err != nil {
		//nolint:nilerr // validation failure returned in result struct, not as error
		return &VerifyResult{Valid: false, Error: "invalid validAfter"}, nil
	}
	validBefore, err := parseUint256String(auth.ValidBefore)
	if err != nil {
		//nolint:nilerr // validation failure returned in result struct, not as error
		return &VerifyResult{Valid: false, Error: "invalid validBefore"}, nil
	}

	if validAfter.Cmp(nowBig) > 0 {
		return &VerifyResult{Valid: false, Error: "authorization not yet valid"}, nil
	}
	if validBefore.Cmp(validAfter) <= 0 {
		return &VerifyResult{Valid: false, Error: "invalid authorization validity window"}, nil
	}
	settlementDeadline := big.NewInt(time.Now().Add(x402SettlementValidityMargin).Unix())
	if validBefore.Cmp(settlementDeadline) < 0 {
		return &VerifyResult{Valid: false, Error: "authorization expires too soon to settle"}, nil
	}

	// Verify EIP-712 signature and recover signer address
	signerAddr, err := h.recoverEIP3009Signer(payload, network)
	if err != nil {
		return &VerifyResult{Valid: false, Error: fmt.Sprintf("signature verification failed: %v", err)}, nil
	}

	// Check signer matches 'from' in authorization
	if !strings.EqualFold(signerAddr, auth.From) {
		return &VerifyResult{Valid: false, Error: "signer does not match from address"}, nil
	}
	if facilitatorPayer != "" && !strings.EqualFold(facilitatorPayer, signerAddr) {
		return &VerifyResult{Valid: false, Error: "facilitator payer does not match authorization signer"}, nil
	}

	// Check nonce not already used (on-chain check)
	nonceUsed, nonceErr := h.checkNonceUsed(ctx, network, auth.From, auth.Nonce)
	if nonceErr != nil {
		return &VerifyResult{Valid: false, Error: "failed to verify nonce on-chain"}, nil //nolint:nilerr // verification failures are returned in VerifyResult
	} else if nonceUsed {
		return h.usedNonceResult(ctx, tenantID, payload)
	}

	// Check also in our database (for in-flight transactions)
	nonce, err := padBytes32(auth.Nonce)
	if err != nil {
		return nil, fmt.Errorf("authorization nonce: %w", err)
	}
	count, err := purserdb.New(h.db).CountX402NonceUses(ctx, purserdb.CountX402NonceUsesParams{
		Network: network.Name, PayerAddress: strings.ToLower(auth.From), NonceHex: hex.EncodeToString(nonce),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to check nonce in database: %w", err)
	}
	if count > 0 {
		return h.usedNonceResult(ctx, tenantID, payload)
	}

	// Check payer USDC balance on the specified network
	balance, balanceErr := h.getUSDCBalance(ctx, network, auth.From)
	if balanceErr != nil {
		return &VerifyResult{Valid: false, Error: "failed to verify payer balance"}, nil //nolint:nilerr // verification failures are returned in VerifyResult
	} else if balance.Cmp(amountBig) < 0 {
		return &VerifyResult{Valid: false, Error: "insufficient USDC balance"}, nil
	}

	var profile CryptoBillingProfile
	if err := json.Unmarshal(quote.TaxProfileSnapshot, &profile); err != nil {
		return nil, fmt.Errorf("decode quoted crypto tax profile: %w", err)
	}

	return &VerifyResult{
		Valid:                  true,
		PayerAddress:           signerAddr,
		AmountCents:            quote.CreditAmountCents,
		IsAuthOnly:             false,
		RequiresBillingDetails: quote.TaxDocumentKind == "full" && !profile.Complete(),
	}, nil
}

// EarlierSettlement returns the tenant's settlement of this same signed payment,
// or nil. A settlement of another tenant, or of another payment on the same
// nonce, counts as none, so that a caller learns nothing about it here.
func (h *X402Handler) EarlierSettlement(ctx context.Context, tenantID string, payload *X402PaymentPayload) (*SettlementRow, error) {
	row, err := h.existingSettlementForPayload(ctx, tenantID, payload)
	var conflict x402SettlementConflictError
	if errors.As(err, &conflict) {
		return nil, nil //nolint:nilnil // nil is the answer "none".
	}
	if err != nil || row == nil || row.AuthPayload == "" {
		return nil, err
	}
	return row, nil
}

func (h *X402Handler) verifiedEarlier(ctx context.Context, tenantID string, payload *X402PaymentPayload) (*VerifyResult, error) {
	row, err := h.EarlierSettlement(ctx, tenantID, payload)
	if err != nil || row == nil {
		return nil, err
	}
	return &VerifyResult{Valid: true, PayerAddress: strings.ToLower(payload.Payload.Authorization.From), AmountCents: row.AmountCents}, nil
}

// usedNonceResult judges a payment whose nonce is taken. It looks for the
// payment's own settlement again, because the same payment sent twice at once
// can have been recorded since the verification began.
func (h *X402Handler) usedNonceResult(ctx context.Context, tenantID string, payload *X402PaymentPayload) (*VerifyResult, error) {
	if earlier, err := h.verifiedEarlier(ctx, tenantID, payload); earlier != nil || err != nil {
		return earlier, err
	}
	if _, err := h.existingSettlementForPayload(ctx, tenantID, payload); err != nil {
		var conflict x402SettlementConflictError
		if !errors.As(countX402Conflict(err), &conflict) {
			return nil, err
		}
	}
	return &VerifyResult{Valid: false, Error: "nonce already used"}, nil
}

// RequiredTopupUSDCents is the minimum USD amount a durable quote asks for.
func (h *X402Handler) RequiredTopupUSDCents() int64 {
	if h == nil || h.topupUSDCents <= 0 || h.topupUSDCents > maximumX402TopupUSDCents {
		return defaultX402TopupUSDCents
	}
	return h.topupUSDCents
}

// SettlePayment submits the transferWithAuthorization transaction and waits for
// confirmed credit. Zero-value authorizations are rejected by VerifyPayment.
func (h *X402Handler) SettlePayment(ctx context.Context, tenantID string, payload *X402PaymentPayload, clientIP string) (*SettleResult, error) {
	existing, err := h.existingSettlementForPayload(ctx, tenantID, payload)
	if err != nil {
		var conflict x402SettlementConflictError
		if errors.As(countX402Conflict(err), &conflict) {
			return &SettleResult{Success: false, Error: err.Error()}, nil
		}
		return nil, err
	}
	if existing != nil {
		return h.buildIdempotentSettleResult(ctx, tenantID, existing, clientIP)
	}
	if err := h.tenants.Require(ctx, tenantID); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrTenantMayNotSettle, err)
	}

	// First verify
	verifyResult, err := h.VerifyPayment(ctx, tenantID, payload, clientIP)
	if err != nil {
		return nil, err
	}
	if !verifyResult.Valid {
		return &SettleResult{Success: false, Error: verifyResult.Error}, nil
	}

	if verifyResult.RequiresBillingDetails {
		return &SettleResult{
			Success:          false,
			Error:            "a customer legal name, billing email, and postal address are required for this payment's tax document",
			ErrorCode:        "BILLING_PROFILE_REQUIRED",
			SettlementStatus: "failed",
		}, nil
	}
	if err := h.enforceSettlementRateLimits(ctx, tenantID, clientIP, payload.Network, verifyResult.PayerAddress, payload.QuoteID); err != nil {
		return &SettleResult{Success: false, Error: err.Error()}, nil
	}
	if payload.X402Version == 2 {
		claimed, claimErr := h.claimPaymentQuote(ctx, payload.QuoteID)
		if claimErr != nil {
			return nil, claimErr
		}
		if !claimed {
			existing, existingErr := h.existingSettlementForPayload(ctx, tenantID, payload)
			if existingErr != nil {
				return nil, countX402Conflict(existingErr)
			}
			if existing != nil {
				return h.buildIdempotentSettleResult(ctx, tenantID, existing, clientIP)
			}
			quote, _, quoteErr := h.loadPaymentQuote(ctx, tenantID, payload.QuoteID)
			if quoteErr != nil {
				return nil, quoteErr
			}
			if !time.Now().UTC().Before(quote.ExpiresAt) {
				return &SettleResult{Success: false, Error: "x402 quote expired", SettlementStatus: "failed"}, nil
			}
			return pendingX402SettleResult("", payload.Network), nil
		}
	}

	// Get network config (already validated in VerifyPayment, but get it again for use here).
	var network NetworkConfig
	var settlementQuote *X402PaymentQuote
	if payload.X402Version == 2 {
		settlementQuote, network, err = h.validateV2Quote(ctx, tenantID, payload)
	} else {
		network, err = h.getNetworkConfig(payload.Network)
	}
	if err != nil {
		//nolint:nilerr // settlement failure returned in result struct, not as error
		return &SettleResult{Success: false, Error: err.Error()}, nil
	}
	settlementNetwork, _ := x402CAIP2Network(network)

	auth := payload.Payload.Authorization

	// Durable intent first so a chain-broadcast failure or post-broadcast DB
	// failure is recoverable by the reconciler via authorizationState.
	nonceID, inserted, existing, err := h.recordSettlementIntent(ctx, network.Name, auth.From, auth.Nonce, tenantID, verifyResult.AmountCents, clientIP, payload)
	if err != nil {
		if payload.X402Version == 2 {
			_ = purserdb.New(h.db).ResetClaimingX402Quote(ctx, payload.QuoteID)
		}
		return &SettleResult{
			Success: false,
			Error:   fmt.Sprintf("failed to record settlement intent: %v", err),
		}, nil
	}
	if !inserted {
		return h.buildIdempotentSettleResult(ctx, tenantID, existing, clientIP)
	}

	var txHash string
	embedded := payload.X402Version != 2 || h.facilitatorProvider == "self"
	if payload.X402Version == 2 && h.facilitatorProvider != "self" {
		txHash, err = h.settleWithFacilitator(ctx, payload, settlementQuote)
	} else {
		txHash, err = h.submitDurableTransferWithAuthorization(ctx, nonceID, payload, network)
	}
	if err != nil {
		if txHash != "" {
			if payload.X402Version == 2 {
				_ = purserdb.New(h.db).MarkClaimingX402QuoteUnknown(context.Background(), payload.QuoteID)
			}
			return pendingX402SettleResult(txHash, settlementNetwork), nil
		}
		h.markSettlementFailed(ctx, nonceID, err.Error())
		return &SettleResult{
			Success:          false,
			Error:            fmt.Sprintf("settlement preparation failed: %v", err),
			ErrorCode:        "SETTLEMENT_FAILED",
			SettlementStatus: "failed",
			Network:          settlementNetwork,
		}, nil
	}

	if !embedded {
		if mErr := h.markSettlementSubmitted(ctx, nonceID, txHash); mErr != nil {
			h.logger.WithError(mErr).WithFields(logging.Fields{
				"nonce_id": nonceID,
				"tx_hash":  txHash,
			}).Error("Chain broadcast succeeded but DB update failed; reconciler will recover")
			return pendingX402SettleResult(txHash, settlementNetwork), nil
		}
	}

	receipt, err := h.waitForSettlementConfirmation(ctx, network, txHash, auth)
	if err != nil {
		if errors.Is(err, errX402TransactionReverted) {
			h.markSettlementFailed(ctx, nonceID, "transaction reverted on-chain")
			return revertedX402SettleResult(txHash, settlementNetwork), nil
		}
		// The broadcast outcome is durable and remains pending. A timeout or RPC
		// error is an unknown outcome, not a failure: the reconciler or an
		// idempotent retry will resolve it from the canonical receipt.
		h.logger.WithError(err).WithFields(logging.Fields{
			"nonce_id": nonceID,
			"tx_hash":  txHash,
		}).Warn("x402 settlement is awaiting confirmation")
		if payload.X402Version == 2 {
			_ = purserdb.New(h.db).MarkSettlingX402QuoteUnknown(ctx, payload.QuoteID)
		}
		return pendingX402SettleResult(txHash, settlementNetwork), nil
	}

	blockNumber := parseHexInt64(receipt.BlockNumber)
	gasUsed := parseHexInt64(receipt.GasUsed)
	newBalance, err := h.confirmAndCreditSettlement(ctx, tenantID, verifyResult.AmountCents, nonceID, txHash, blockNumber, gasUsed)
	if err != nil {
		return &SettleResult{
			Success: false,
			TxHash:  txHash,
			Error:   fmt.Sprintf("failed to commit confirmed settlement: %v", err),
		}, nil
	}

	invoiceNumber := h.finalizeConfirmedSettlementEffects(ctx, SettlementRow{
		ID:          nonceID,
		Network:     network.Name,
		TxHash:      txHash,
		TenantID:    tenantID,
		AmountCents: verifyResult.AmountCents,
		Status:      "confirmed",
		ClientIP:    clientIP,
	})

	h.logger.WithFields(logging.Fields{
		"tenant_id":    tenantID,
		"amount_cents": verifyResult.AmountCents,
		"tx_hash":      txHash,
		"network":      network.Name,
		"new_balance":  newBalance,
		"invoice":      invoiceNumber,
	}).Info("x402 payment settled")

	return &SettleResult{
		Success:          true,
		TxHash:           txHash,
		CreditedCents:    verifyResult.AmountCents,
		Currency:         billing.LedgerCurrency,
		NewBalanceCents:  newBalance,
		InvoiceNumber:    invoiceNumber,
		SettlementStatus: "confirmed",
		Network:          settlementNetwork,
	}, nil
}

func revertedX402SettleResult(txHash, network string) *SettleResult {
	return &SettleResult{
		TxHash: txHash, Network: network, Error: "settlement reverted on-chain",
		ErrorCode: "SETTLEMENT_FAILED", SettlementStatus: "failed",
	}
}

func pendingX402SettleResult(txHash, network string) *SettleResult {
	return &SettleResult{
		Success:          false,
		TxHash:           txHash,
		Error:            "settlement is pending confirmation; retry the same signed payment",
		ErrorCode:        "SETTLEMENT_PENDING",
		SettlementStatus: "pending",
		Network:          network,
	}
}

// SettlementRow describes an existing x402_nonces row returned when an
// idempotent settle hits a row already inserted by an earlier request.
type SettlementRow struct {
	ID          string
	Network     string
	TxHash      string
	TenantID    string
	AmountCents int64
	Status      string
	ClientIP    string
	AuthPayload string
}

type x402SettlementConflictError struct {
	msg string
}

func (e x402SettlementConflictError) Error() string {
	return e.msg
}

// newX402SettlementConflict counts and returns the refusal of a payment.
func newX402SettlementConflict(msg string) error {
	return countX402Conflict(x402SettlementConflictError{msg: msg})
}

// countX402Conflict counts err if it is a conflict. Looking a settlement up does
// not count; refusing the payment for it does, once.
func countX402Conflict(err error) error {
	var conflict x402SettlementConflictError
	if errors.As(err, &conflict) {
		x402AuthorizationConflicts.Inc()
	}
	return err
}

func (h *X402Handler) existingSettlementForPayload(ctx context.Context, tenantID string, payload *X402PaymentPayload) (*SettlementRow, error) {
	if payload == nil || payload.Payload == nil || payload.Payload.Authorization == nil {
		return nil, nil
	}
	auth := payload.Payload.Authorization
	if strings.TrimSpace(auth.Value) == "" {
		return nil, nil
	}
	amount, ok := new(big.Int).SetString(auth.Value, 10)
	if !ok || amount.Sign() == 0 {
		return nil, nil
	}
	storageNetwork := payload.Network
	if payload.X402Version == 2 {
		if network, err := h.networkForCAIP2(payload.Network); err == nil {
			storageNetwork = network.Name
		}
	}

	stored, err := purserdb.New(h.db).GetX402SettlementByIdentity(ctx, purserdb.GetX402SettlementByIdentityParams{
		Network: storageNetwork, PayerAddress: strings.ToLower(auth.From), Nonce: auth.Nonce,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("check existing settlement: %w", err)
	}
	if stored.TenantID != tenantID {
		return nil, x402SettlementConflictError{msg: "nonce already used by another tenant"}
	}
	if stored.AuthPayload != "" && !sameX402Payment(stored.AuthPayload, stored.QuoteID, payload) {
		return nil, x402SettlementConflictError{msg: "nonce already used for a different authorization"}
	}
	row := SettlementRow{ID: stored.ID, Network: stored.Network, TxHash: stored.TxHash.String,
		TenantID: stored.TenantID, AmountCents: stored.AmountCents, Status: stored.Status,
		ClientIP: stored.ClientIp, AuthPayload: stored.AuthPayload}
	return &row, nil
}

// paidTerms is the scheme and network the payment is for. A stored payment can
// carry other top-level values than the accepted requirements it was settled by.
func (p *X402PaymentPayload) paidTerms() (scheme, network string) {
	if p.X402Version == 2 && p.Accepted != nil {
		return p.Accepted.Scheme, p.Accepted.Network
	}
	return p.Scheme, p.Network
}

// sameX402Payment reports whether a stored settlement is of this payment: the
// same signed authorization, for the same quote.
func sameX402Payment(storedPayload, storedQuoteID string, current *X402PaymentPayload) bool {
	return sameX402Payload(storedPayload, current) &&
		(storedQuoteID == "" || strings.EqualFold(storedQuoteID, current.QuoteID))
}

func sameX402Payload(stored string, current *X402PaymentPayload) bool {
	var prev X402PaymentPayload
	if err := json.Unmarshal([]byte(stored), &prev); err != nil {
		return false
	}
	if current == nil || current.Payload == nil || current.Payload.Authorization == nil ||
		prev.Payload == nil || prev.Payload.Authorization == nil {
		return false
	}
	a, b := prev.Payload.Authorization, current.Payload.Authorization
	prevScheme, prevNetwork := prev.paidTerms()
	scheme, network := current.paidTerms()
	return prev.X402Version == current.X402Version &&
		prevScheme == scheme &&
		prevNetwork == network &&
		sameX402Terms(prev.Accepted, current.Accepted) &&
		prev.Payload.Signature == current.Payload.Signature &&
		a.From == b.From &&
		a.To == b.To &&
		a.Value == b.Value &&
		a.ValidAfter == b.ValidAfter &&
		a.ValidBefore == b.ValidBefore &&
		a.Nonce == b.Nonce
}

// sameX402Terms compares what a payment accepted. The extensions are not stored;
// the quote they name is.
func sameX402Terms(a, b *X402AcceptedRequirements) bool {
	if a == nil || b == nil {
		return a == b
	}
	return strings.EqualFold(a.Asset, b.Asset) && a.Amount == b.Amount &&
		strings.EqualFold(a.PayTo, b.PayTo) && a.MaxTimeoutSeconds == b.MaxTimeoutSeconds
}

// recordSettlementIntent writes the durable pre-submit record. If a row for
// (network, payer, nonce) already exists, returns inserted=false and the
// existing row. The auth payload is stored as JSONB so the reconciler can
// replay the authorization on submit failure.
func (h *X402Handler) recordSettlementIntent(ctx context.Context, network, payerAddress, nonce, tenantID string, amountCents int64, clientIP string, payload *X402PaymentPayload) (string, bool, *SettlementRow, error) {
	payloadJSON, err := json.Marshal(payload)
	if err != nil {
		return "", false, nil, fmt.Errorf("marshal auth payload: %w", err)
	}

	queries := purserdb.New(h.db)
	inserted, err := queries.UpsertX402SettlementIntent(ctx, purserdb.UpsertX402SettlementIntentParams{
		Network: network, PayerAddress: strings.ToLower(payerAddress), Nonce: nonce, TenantID: tenantID,
		AmountCents: amountCents, AuthPayload: payloadJSON, ClientIp: clientIP, QuoteID: payload.QuoteID,
		SettlementProvider: sql.NullString{String: h.facilitatorProvider, Valid: h.facilitatorProvider != ""},
	})
	if err == nil {
		return inserted.ID, true, nil, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", false, nil, err
	}

	stored, err := queries.GetX402SettlementByIdentity(ctx, purserdb.GetX402SettlementByIdentityParams{
		Network: network, PayerAddress: strings.ToLower(payerAddress), Nonce: nonce,
	})
	if err != nil {
		return "", false, nil, fmt.Errorf("load conflicting settlement intent: %w", err)
	}
	if stored.TenantID != tenantID {
		return "", false, nil, newX402SettlementConflict("nonce already used by another tenant")
	}
	if stored.AmountCents != amountCents {
		return "", false, nil, newX402SettlementConflict("nonce already used for a different amount")
	}
	if stored.AuthPayload != "" && !sameX402Payment(stored.AuthPayload, stored.QuoteID, payload) {
		return "", false, nil, newX402SettlementConflict("nonce already used for a different authorization")
	}
	return stored.ID, false, &SettlementRow{
		ID:          stored.ID,
		Network:     network,
		TxHash:      stored.TxHash.String,
		TenantID:    stored.TenantID,
		AmountCents: stored.AmountCents,
		Status:      stored.Status,
		ClientIP:    stored.ClientIp,
		AuthPayload: stored.AuthPayload,
	}, nil
}

// markSettlementSubmitted promotes a 'submitting' row to 'pending' once the
// on-chain transferWithAuthorization broadcast has returned a tx hash.
func (h *X402Handler) markSettlementSubmitted(ctx context.Context, nonceID, txHash string) error {
	queries := purserdb.New(h.db)
	rows, err := queries.MarkX402SettlementSubmitted(ctx, purserdb.MarkX402SettlementSubmittedParams{
		TxHash: sql.NullString{String: txHash, Valid: txHash != ""}, NonceID: nonceID,
	})
	if err != nil {
		return err
	}
	if rows == 0 {
		return fmt.Errorf("intent %s not in submitting state", nonceID)
	}
	_ = queries.MarkX402QuoteSettlingForNonce(ctx, nonceID)
	return nil
}

func (h *X402Handler) markSettlementFailed(ctx context.Context, nonceID, reason string) {
	queries := purserdb.New(h.db)
	if err := queries.MarkActiveX402SettlementFailed(ctx, purserdb.MarkActiveX402SettlementFailedParams{
		Reason: sql.NullString{String: reason, Valid: reason != ""}, NonceID: nonceID,
	}); err != nil {
		h.logger.WithError(err).WithField("nonce_id", nonceID).Error("Failed to mark x402 settlement failed")
	}
	_ = queries.MarkX402QuoteFailedForNonce(ctx, purserdb.MarkX402QuoteFailedForNonceParams{
		Reason: sql.NullString{String: reason, Valid: reason != ""}, NonceID: nonceID,
	})
	attemptState := "broadcast_unknown"
	if strings.Contains(strings.ToLower(reason), "revert") {
		attemptState = "reverted"
	}
	_ = queries.MarkX402SettlementAttemptsFailed(ctx, purserdb.MarkX402SettlementAttemptsFailedParams{
		AttemptState: attemptState, Reason: sql.NullString{String: reason, Valid: reason != ""}, NonceID: nonceID,
	})
}

// confirmAndCreditSettlement makes confirmed chain state and spendable credit
// visible in one database transaction. The settlement row is locked before the
// tenant balance, giving concurrent handler/reconciler attempts one ordering.
func (h *X402Handler) confirmAndCreditSettlement(ctx context.Context, tenantID string, amountCents int64, nonceID, txHash string, blockNumber, gasUsed int64) (int64, error) {
	return confirmAndCreditX402Settlement(ctx, h.db, tenantID, amountCents, nonceID, txHash, blockNumber, gasUsed)
}

func confirmAndCreditX402Settlement(ctx context.Context, db *sql.DB, tenantID string, amountCents int64, nonceID, txHash string, blockNumber, gasUsed int64) (int64, error) {
	var newBalance int64
	err := database.WithRetryablePostgresTx(ctx, db, nil, func(tx *sql.Tx) error {
		queries := purserdb.New(tx)
		stored, err := queries.LockX402SettlementForConfirmation(ctx, nonceID)
		if err != nil {
			return err
		}
		if stored.TenantID != tenantID || stored.AmountCents != amountCents || !stored.TxHash.Valid || !strings.EqualFold(stored.TxHash.String, txHash) {
			return fmt.Errorf("settlement identity changed while confirming")
		}
		if stored.Status == "failed" || stored.Status == "submitting" {
			return fmt.Errorf("settlement is in non-confirmable state %q", stored.Status)
		}

		newBalance, err = creditX402PrepaidBalanceTx(ctx, tx, tenantID, amountCents, nonceID, txHash, "x402 USDC payment")
		if err != nil {
			return err
		}
		if err = completeX402AdvanceTx(ctx, tx, tenantID, nonceID, txHash, amountCents, newBalance); err != nil {
			return err
		}
		err = queries.ConfirmX402Settlement(ctx, purserdb.ConfirmX402SettlementParams{
			BlockNumber: sql.NullInt64{Int64: blockNumber, Valid: true}, GasUsed: sql.NullInt64{Int64: gasUsed, Valid: true}, NonceID: nonceID,
		})
		if err != nil {
			return err
		}
		if err = queries.ConfirmX402SettlementAttempt(ctx, purserdb.ConfirmX402SettlementAttemptParams{NonceID: nonceID, TxHash: txHash}); err != nil {
			return err
		}
		if err = queries.ConfirmX402PaymentQuoteForNonce(ctx, purserdb.ConfirmX402PaymentQuoteForNonceParams{
			TxHash: sql.NullString{String: txHash, Valid: txHash != ""}, NonceID: nonceID,
		}); err != nil {
			return err
		}
		return queries.RecordX402SettlementConfirmedAfterQuoteExpiry(ctx, nonceID)
	})
	if err != nil {
		return 0, err
	}
	return newBalance, nil
}

func (h *X402Handler) buildIdempotentSettleResult(ctx context.Context, tenantID string, row *SettlementRow, clientIP string) (*SettleResult, error) {
	if row == nil {
		return &SettleResult{Success: false, Error: "settlement unavailable"}, nil
	}
	settlementNetwork := ""
	if network, err := h.getNetworkConfig(row.Network); err == nil {
		settlementNetwork, _ = x402CAIP2Network(network)
	}
	if row.Status == "failed" {
		return &SettleResult{
			Success:          false,
			Error:            "settlement failed",
			ErrorCode:        "SETTLEMENT_FAILED",
			SettlementStatus: "failed",
			TxHash:           row.TxHash,
			Network:          settlementNetwork,
		}, nil
	}
	if row.Status == "submitting" {
		return pendingX402SettleResult(row.TxHash, settlementNetwork), nil
	}

	if row.TxHash != "" {
		creditExists, err := h.x402BalanceTransactionExists(ctx, tenantID, row.ID, "x402_payment", "topup")
		if err != nil {
			return nil, err
		}
		if !creditExists || row.Status != "confirmed" {
			if row.Network == "" {
				return pendingX402SettleResult(row.TxHash, settlementNetwork), nil
			}
			network, networkErr := h.getNetworkConfig(row.Network)
			if networkErr != nil {
				return nil, networkErr
			}
			auth, authErr := authorizationFromStoredPayload(row.AuthPayload)
			if authErr != nil {
				return nil, authErr
			}
			receipt, waitErr := h.waitForSettlementConfirmation(ctx, network, row.TxHash, auth)
			if waitErr != nil {
				if errors.Is(waitErr, errX402TransactionReverted) {
					h.markSettlementFailed(ctx, row.ID, "transaction reverted on-chain")
					return revertedX402SettleResult(row.TxHash, settlementNetwork), nil
				}
				return pendingX402SettleResult(row.TxHash, settlementNetwork), nil
			}
			if _, confirmErr := h.confirmAndCreditSettlement(ctx, tenantID, row.AmountCents, row.ID, row.TxHash, parseHexInt64(receipt.BlockNumber), parseHexInt64(receipt.GasUsed)); confirmErr != nil {
				return nil, confirmErr
			}
			row.Status = "confirmed"
		}
	}

	currentBalance, err := h.getCurrentBalance(ctx, tenantID, billing.LedgerCurrency)
	if err != nil {
		return nil, err
	}

	if row.ClientIP == "" {
		row.ClientIP = clientIP
	}
	invoiceNumber := h.finalizeConfirmedSettlementEffects(ctx, *row)

	return &SettleResult{
		Success:          true,
		TxHash:           row.TxHash,
		CreditedCents:    row.AmountCents,
		Currency:         billing.LedgerCurrency,
		NewBalanceCents:  currentBalance,
		InvoiceNumber:    invoiceNumber,
		SettlementStatus: "confirmed",
		Network:          settlementNetwork,
	}, nil
}

// recoverEIP3009Signer recovers the signer address from an EIP-3009 transferWithAuthorization
// The signature is over the EIP-712 typed data hash
func (h *X402Handler) recoverEIP3009Signer(payload *X402PaymentPayload, network NetworkConfig) (string, error) {
	// EIP-712 domain for USDC on the specified network
	domainSeparator := h.getUSDCDomainSeparator(network)

	// Build the TransferWithAuthorization struct hash
	auth := payload.Payload.Authorization
	structHash, err := h.hashTransferWithAuthorization(auth)
	if err != nil {
		return "", fmt.Errorf("encode authorization: %w", err)
	}

	// EIP-712 hash: keccak256("\x19\x01" + domainSeparator + structHash)
	messageHash := keccak256(
		[]byte{0x19, 0x01},
		domainSeparator,
		structHash,
	)

	// Parse signature
	sig, err := hex.DecodeString(strings.TrimPrefix(payload.Payload.Signature, "0x"))
	if err != nil {
		return "", fmt.Errorf("invalid signature hex: %w", err)
	}
	if len(sig) != 65 {
		return "", fmt.Errorf("signature must be 65 bytes, got %d", len(sig))
	}

	// Recover public key from signature
	// sig = r (32) + s (32) + v (1)
	r := new(big.Int).SetBytes(sig[0:32])
	s := new(big.Int).SetBytes(sig[32:64])
	v := sig[64]

	// Ethereum uses v = 27 or 28, some use 0 or 1
	if v < 27 {
		v += 27
	}
	if v != 27 && v != 28 {
		return "", fmt.Errorf("invalid recovery id: %d", v)
	}

	recoveredAddr, err := ecrecover(messageHash, r, s, v)
	if err != nil {
		return "", fmt.Errorf("ecrecover failed: %w", err)
	}

	return recoveredAddr, nil
}

// getUSDCDomainSeparator returns the EIP-712 domain separator for USDC on a given network
func (h *X402Handler) getUSDCDomainSeparator(network NetworkConfig) []byte {
	// EIP-712 domain:
	// name: the contract's live name() value (normally "USD Coin"; Base
	// Sepolia's Circle test token uses "USDC")
	// version: "2" (Circle's USDC v2)
	// chainId: network-specific
	// verifyingContract: USDC contract address on that network

	chainId := big.NewInt(network.ChainID)

	// keccak256("EIP712Domain(string name,string version,uint256 chainId,address verifyingContract)")
	typeHash := keccak256([]byte("EIP712Domain(string name,string version,uint256 chainId,address verifyingContract)"))

	domainName := network.USDCDomainName
	if domainName == "" {
		domainName = "USD Coin"
	}
	nameHash := keccak256([]byte(domainName))
	versionHash := keccak256([]byte("2"))

	contractAddr, _ := hex.DecodeString(strings.TrimPrefix(network.USDCContract, "0x"))
	contractAddrPadded := make([]byte, 32)
	copy(contractAddrPadded[12:], contractAddr)

	chainIdBytes := make([]byte, 32)
	chainId.FillBytes(chainIdBytes)

	return keccak256(
		typeHash,
		nameHash,
		versionHash,
		chainIdBytes,
		contractAddrPadded,
	)
}

// hashTransferWithAuthorization computes the EIP-712 struct hash for
// TransferWithAuthorization. It returns an error rather than panicking or
// silently zero-padding when a field is not a valid address / uint256 / bytes32,
// so a malformed authorization can never be signed or replayed as a valid one.
func (h *X402Handler) hashTransferWithAuthorization(auth *X402Authorization) ([]byte, error) {
	// keccak256("TransferWithAuthorization(address from,address to,uint256 value,uint256 validAfter,uint256 validBefore,bytes32 nonce)")
	typeHash := keccak256([]byte("TransferWithAuthorization(address from,address to,uint256 value,uint256 validAfter,uint256 validBefore,bytes32 nonce)"))

	from, err := padAddress(auth.From)
	if err != nil {
		return nil, fmt.Errorf("from: %w", err)
	}
	to, err := padAddress(auth.To)
	if err != nil {
		return nil, fmt.Errorf("to: %w", err)
	}
	value, err := padUint256(auth.Value)
	if err != nil {
		return nil, fmt.Errorf("value: %w", err)
	}
	validAfter, err := padUint256(auth.ValidAfter)
	if err != nil {
		return nil, fmt.Errorf("validAfter: %w", err)
	}
	validBefore, err := padUint256(auth.ValidBefore)
	if err != nil {
		return nil, fmt.Errorf("validBefore: %w", err)
	}
	nonce, err := padBytes32(auth.Nonce)
	if err != nil {
		return nil, fmt.Errorf("nonce: %w", err)
	}

	return keccak256(
		typeHash,
		from,
		to,
		value,
		validAfter,
		validBefore,
		nonce,
	), nil
}

func transferWithAuthorizationCallData(payload *X402PaymentPayload) ([]byte, error) {
	if payload == nil || payload.Payload == nil || payload.Payload.Authorization == nil {
		return nil, fmt.Errorf("invalid transfer authorization payload")
	}
	auth := payload.Payload.Authorization
	sig, err := hex.DecodeString(strings.TrimPrefix(payload.Payload.Signature, "0x"))
	if err != nil {
		return nil, fmt.Errorf("invalid signature: %w", err)
	}
	if len(sig) != 65 {
		return nil, fmt.Errorf("signature must be 65 bytes")
	}
	r, s, v := sig[0:32], sig[32:64], sig[64]
	if v < 27 {
		v += 27
	}
	from, err := padAddress(auth.From)
	if err != nil {
		return nil, fmt.Errorf("from: %w", err)
	}
	to, err := padAddress(auth.To)
	if err != nil {
		return nil, fmt.Errorf("to: %w", err)
	}
	value, err := padUint256(auth.Value)
	if err != nil {
		return nil, fmt.Errorf("value: %w", err)
	}
	validAfter, err := padUint256(auth.ValidAfter)
	if err != nil {
		return nil, fmt.Errorf("validAfter: %w", err)
	}
	validBefore, err := padUint256(auth.ValidBefore)
	if err != nil {
		return nil, fmt.Errorf("validBefore: %w", err)
	}
	nonceBytes, err := padBytes32(auth.Nonce)
	if err != nil {
		return nil, fmt.Errorf("nonce: %w", err)
	}

	callData := keccak256([]byte("transferWithAuthorization(address,address,uint256,uint256,uint256,bytes32,uint8,bytes32,bytes32)"))[0:4]
	callData = append(callData, from...)
	callData = append(callData, to...)
	callData = append(callData, value...)
	callData = append(callData, validAfter...)
	callData = append(callData, validBefore...)
	callData = append(callData, nonceBytes...)
	callData = append(callData, padUint8(v)...)
	callData = append(callData, padBytes32Bytes(r)...)
	callData = append(callData, padBytes32Bytes(s)...)
	return callData, nil
}

func (h *X402Handler) submitDurableTransferWithAuthorization(ctx context.Context, settlementID string, payload *X402PaymentPayload, network NetworkConfig) (string, error) {
	if h.gasWalletPrivKey == "" || h.gasWalletAddress == "" {
		return "", fmt.Errorf("x402 gas wallet not configured")
	}
	callData, err := transferWithAuthorizationCallData(payload)
	if err != nil {
		return "", err
	}
	if err := h.simulateTransfer(ctx, network, callData); err != nil {
		return "", fmt.Errorf("simulation failed: %w", err)
	}
	txHash, err := h.prepareEmbeddedSettlementAttempt(ctx, settlementID, network, network.USDCContract, callData)
	if err != nil {
		return "", err
	}
	_, broadcastErr := h.rebroadcastPreparedSettlementAttempt(ctx, settlementID, network)
	return txHash, broadcastErr
}

// prepareEmbeddedSettlementAttempt signs the settlement transaction under the relayer nonce lock and stores the signed
// attempt before anything is broadcast. The chain is read before the lock, which every payment through this relayer
// takes: the nonce is never below the next one after the stored attempts, so an older chain nonce cannot reuse one.
// The body leaves the process only through this transaction, so a replay re-signs.
func (h *X402Handler) prepareEmbeddedSettlementAttempt(ctx context.Context, settlementID string, network NetworkConfig, to string, data []byte) (string, error) {
	lockKey := fmt.Sprintf("x402-relayer:%d:%s", network.ChainID, strings.ToLower(h.gasWalletAddress))
	txHash, err := purserdb.New(h.db).GetFirstX402SettlementAttemptHash(ctx, settlementID)
	if err == nil {
		return txHash, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("prepare embedded settlement attempt: %w", err)
	}
	chainNonce, err := h.getNonce(ctx, network, h.gasWalletAddress)
	if err != nil {
		return "", fmt.Errorf("prepare embedded settlement attempt: read pending relayer nonce: %w", err)
	}
	if chainNonce > math.MaxInt64 {
		return "", fmt.Errorf("prepare embedded settlement attempt: pending relayer nonce exceeds durable database range")
	}
	gasPrice, err := h.getGasPrice(ctx, network)
	if err != nil {
		return "", fmt.Errorf("prepare embedded settlement attempt: read gas price: %w", err)
	}
	priorityFee, err := h.getPriorityFee(ctx, network)
	if err != nil {
		return "", fmt.Errorf("prepare embedded settlement attempt: read priority fee: %w", err)
	}
	maxFee := new(big.Int).Mul(gasPrice, big.NewInt(2))
	maxFee.Add(maxFee, priorityFee)
	err = database.WithRetryablePostgresTx(ctx, h.db, nil, func(tx *sql.Tx) error {
		txHash = ""
		queries := purserdb.New(tx)
		if err := queries.AcquireX402RelayerNonceLock(ctx, lockKey); err != nil {
			return fmt.Errorf("acquire relayer nonce lock: %w", err)
		}

		existingHash, err := queries.GetFirstX402SettlementAttemptHash(ctx, settlementID)
		if err == nil {
			txHash = existingHash
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}

		durableNext, err := queries.GetNextDurableX402RelayerNonce(ctx, purserdb.GetNextDurableX402RelayerNonceParams{
			Network: network.Name, RelayerAddress: h.gasWalletAddress,
		})
		if err != nil {
			return fmt.Errorf("read durable relayer nonce: %w", err)
		}
		relayerNonce := chainNonce
		if durableNext > int64(relayerNonce) {
			relayerNonce = uint64(durableNext)
		}

		const gasLimit = uint64(150000)
		rawTx, err := h.signDynamicFeeTransaction(relayerNonce, to, big.NewInt(0), gasLimit, maxFee, priorityFee, data, big.NewInt(network.ChainID))
		if err != nil {
			return err
		}
		signedHash := crypto.Keccak256Hash(rawTx).Hex()
		if err := queries.InsertPreparedX402SettlementAttempt(ctx, purserdb.InsertPreparedX402SettlementAttemptParams{
			SettlementID: settlementID, Network: network.Name, ChainID: network.ChainID,
			RelayerAddress: h.gasWalletAddress, RelayerNonce: int64(relayerNonce), SignedRawTransaction: rawTx,
			TransactionHash: signedHash, GasLimit: int64(gasLimit), MaxFeePerGas: maxFee.String(),
			MaxPriorityFeePerGas: priorityFee.String(),
		}); err != nil {
			return fmt.Errorf("persist embedded settlement attempt: %w", err)
		}
		rows, err := queries.SetX402SettlementPrecomputedHash(ctx, purserdb.SetX402SettlementPrecomputedHashParams{
			TxHash: signedHash, SettlementID: settlementID,
		})
		if err != nil {
			return fmt.Errorf("persist precomputed settlement hash: %w", err)
		}
		if rows != 1 {
			return fmt.Errorf("settlement claim changed before durable attempt commit")
		}
		txHash = signedHash
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("prepare embedded settlement attempt: %w", err)
	}
	return txHash, nil
}

func (h *X402Handler) rebroadcastPreparedSettlementAttempt(ctx context.Context, settlementID string, network NetworkConfig) (string, error) {
	attempt, err := purserdb.New(h.db).GetPreparedX402SettlementAttempt(ctx, settlementID)
	if err != nil {
		return "", fmt.Errorf("load prepared settlement attempt: %w", err)
	}
	var rpcHash string
	err = h.rpc.Call(ctx, network, "eth_sendRawTransaction", []any{"0x" + hex.EncodeToString(attempt.SignedRawTransaction)}, &rpcHash)
	if err != nil {
		h.recordEmbeddedBroadcastOutcome(settlementID, "broadcast_unknown", err.Error())
		return attempt.TransactionHash, fmt.Errorf("broadcast outcome unknown for %s: %w", attempt.TransactionHash, err)
	}
	if rpcHash == "" || !strings.EqualFold(rpcHash, attempt.TransactionHash) {
		err = fmt.Errorf("RPC returned transaction hash %q, expected %s", rpcHash, attempt.TransactionHash)
		h.recordEmbeddedBroadcastOutcome(settlementID, "broadcast_unknown", err.Error())
		return attempt.TransactionHash, err
	}
	if err := h.markEmbeddedSettlementBroadcast(settlementID, attempt.TransactionHash); err != nil {
		return attempt.TransactionHash, err
	}
	return attempt.TransactionHash, nil
}

func (h *X402Handler) recordEmbeddedBroadcastOutcome(settlementID, state, detail string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = purserdb.New(h.db).RecordX402EmbeddedBroadcastOutcome(ctx, purserdb.RecordX402EmbeddedBroadcastOutcomeParams{
		State: state, Detail: sql.NullString{String: detail, Valid: detail != ""}, SettlementID: settlementID,
	})
}

func (h *X402Handler) markEmbeddedSettlementBroadcast(settlementID, txHash string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return database.WithRetryablePostgresTx(ctx, h.db, nil, func(tx *sql.Tx) error {
		queries := purserdb.New(tx)
		if err := queries.MarkX402EmbeddedAttemptBroadcast(ctx, purserdb.MarkX402EmbeddedAttemptBroadcastParams{
			SettlementID: settlementID, TxHash: txHash,
		}); err != nil {
			return err
		}
		rows, err := queries.MarkX402EmbeddedSettlementPending(ctx, purserdb.MarkX402EmbeddedSettlementPendingParams{
			TxHash: txHash, SettlementID: settlementID,
		})
		if err != nil {
			return err
		}
		if rows == 0 {
			return fmt.Errorf("settlement %s is not broadcastable", settlementID)
		}
		return queries.MarkX402EmbeddedQuoteSettling(ctx, settlementID)
	})
}

// waitForSettlementConfirmation waits until the transaction has a successful
// receipt at the network's consensus-labelled finality head. A deadline or RPC
// failure leaves the durable settlement in pending state for safe retry and
// background reconciliation; it never creates provisional balance credit.
func (h *X402Handler) waitForSettlementConfirmation(ctx context.Context, network NetworkConfig, txHash string, auth *X402Authorization) (*TransactionReceipt, error) {
	if h.rpc == nil {
		return nil, fmt.Errorf("RPC client unavailable")
	}

	ticker := time.NewTicker(x402ReceiptPollInterval)
	defer ticker.Stop()

	for {
		receipt, err := h.finalizedSettlementReceipt(ctx, network, txHash, auth)
		// Endpoints learn of a new block at different moments, so a missing
		// quorum is asked again like a missing receipt.
		if receipt != nil || (err != nil && !errors.Is(err, errRPCQuorum)) {
			return receipt, err
		}

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}

// finalizedSettlementReceipt returns the transaction's successful receipt once
// its block is finalized and canonical, and nil before that.
func (h *X402Handler) finalizedSettlementReceipt(ctx context.Context, network NetworkConfig, txHash string, auth *X402Authorization) (*TransactionReceipt, error) {
	source := h.quorumSource()
	receipt, err := quorumReceipt(ctx, source, network, txHash)
	if err != nil {
		return nil, fmt.Errorf("get transaction receipt: %w", err)
	}
	if receipt == nil {
		return nil, nil //nolint:nilnil // nil is the answer "not final yet".
	}
	if receipt.Status != "0x1" {
		return nil, errX402TransactionReverted
	}
	if transferErr := validateX402TransferReceipt(receipt, network, auth); transferErr != nil {
		return nil, transferErr
	}
	finality, err := quorumFinalityHead(ctx, source, network)
	if err != nil {
		return nil, err
	}
	blockNumber := parseHexInt64(receipt.BlockNumber)
	if finality.Number < blockNumber {
		return nil, nil //nolint:nilnil // nil is the answer "not final yet".
	}
	canonical, err := quorumBlock(ctx, source, network, blockNumber, false)
	if err != nil {
		return nil, fmt.Errorf("get canonical receipt block: %w", err)
	}
	if !SameBlockHash(receipt.BlockHash, canonical.Hash) {
		return nil, fmt.Errorf("receipt block is not canonical")
	}
	return receipt, nil
}

func authorizationFromStoredPayload(raw string) (*X402Authorization, error) {
	var payload X402PaymentPayload
	if strings.TrimSpace(raw) == "" || json.Unmarshal([]byte(raw), &payload) != nil ||
		payload.Payload == nil || payload.Payload.Authorization == nil {
		return nil, fmt.Errorf("stored x402 authorization is invalid")
	}
	return payload.Payload.Authorization, nil
}

func validateX402TransferReceipt(receipt *TransactionReceipt, network NetworkConfig, auth *X402Authorization) error {
	if receipt == nil || auth == nil {
		return fmt.Errorf("x402 receipt or authorization is missing")
	}
	amount, err := parseUint256String(auth.Value)
	if err != nil {
		return fmt.Errorf("x402 receipt authorization amount: %w", err)
	}
	from, err := padAddress(auth.From)
	if err != nil {
		return fmt.Errorf("x402 receipt authorization from: %w", err)
	}
	to, err := padAddress(auth.To)
	if err != nil {
		return fmt.Errorf("x402 receipt authorization to: %w", err)
	}
	nonce, err := padBytes32(auth.Nonce)
	if err != nil {
		return fmt.Errorf("x402 receipt authorization nonce: %w", err)
	}
	transferTopic := "0x" + hex.EncodeToString(keccak256([]byte("Transfer(address,address,uint256)")))
	wantFrom := "0x" + hex.EncodeToString(from)
	wantTo := "0x" + hex.EncodeToString(to)
	// A Transfer with the same payer, payee and amount is emitted by every
	// payment of that size to the tenant's stable payTo, so it cannot tell two
	// authorizations apart. The token's AuthorizationUsed(authorizer, nonce)
	// event is what binds a transaction hash (ours or a hosted facilitator's)
	// to this exact authorization.
	authorizationUsedTopic := "0x" + hex.EncodeToString(keccak256([]byte("AuthorizationUsed(address,bytes32)")))
	wantNonce := "0x" + hex.EncodeToString(nonce)
	consumed := false
	for _, log := range receipt.Logs {
		if strings.EqualFold(log.Address, network.USDCContract) && len(log.Topics) >= 3 &&
			strings.EqualFold(log.Topics[0], authorizationUsedTopic) &&
			strings.EqualFold(log.Topics[1], wantFrom) && strings.EqualFold(log.Topics[2], wantNonce) {
			consumed = true
			break
		}
	}
	if !consumed {
		return fmt.Errorf("confirmed transaction did not consume this x402 authorization")
	}
	for _, log := range receipt.Logs {
		if !strings.EqualFold(log.Address, network.USDCContract) || len(log.Topics) < 3 ||
			!strings.EqualFold(log.Topics[0], transferTopic) ||
			!strings.EqualFold(log.Topics[1], wantFrom) || !strings.EqualFold(log.Topics[2], wantTo) {
			continue
		}
		value := new(big.Int)
		if _, ok := value.SetString(strings.TrimPrefix(log.Data, "0x"), 16); ok && value.Cmp(amount) == 0 {
			return nil
		}
	}
	return fmt.Errorf("confirmed transaction lacks the exact USDC Transfer event")
}

func (h *X402Handler) creditPrepaidBalanceTx(ctx context.Context, tx *sql.Tx, tenantID string, amountCents int64, nonceID string, txHash string, description string) (int64, error) {
	return creditX402PrepaidBalanceTx(ctx, tx, tenantID, amountCents, nonceID, txHash, description)
}

func creditX402PrepaidBalanceTx(ctx context.Context, tx *sql.Tx, tenantID string, amountCents int64, nonceID string, txHash string, description string) (int64, error) {
	currency := billing.LedgerCurrency
	queries := purserdb.New(tx)
	transactionID := uuid.New()
	referenceType := sql.NullString{String: "x402_payment", Valid: true}
	_, err := queries.InsertReferencedBalanceTransaction(ctx, purserdb.InsertReferencedBalanceTransactionParams{
		ID:              transactionID,
		TenantID:        tenantID,
		AmountCents:     amountCents,
		TransactionType: "topup",
		Description:     sql.NullString{String: fmt.Sprintf("%s (%s)", description, truncateTxHash(txHash)), Valid: true},
		ReferenceID:     nonceID,
		ReferenceType:   referenceType,
		CreatedAt:       sql.NullTime{Time: time.Now(), Valid: true},
	})
	if errors.Is(err, sql.ErrNoRows) {
		existing, existingErr := queries.GetBalanceTransactionByReference(ctx, purserdb.GetBalanceTransactionByReferenceParams{
			TenantID: tenantID, ReferenceType: referenceType, ReferenceID: nonceID,
		})
		if existingErr != nil {
			return 0, existingErr
		}
		return existing.BalanceAfterCents, nil
	}
	if err != nil {
		return 0, err
	}
	standing, err := LockPrepaidStandingTx(ctx, tx, tenantID)
	if err != nil {
		return 0, err
	}
	if err := queries.EnsurePrepaidBalanceRow(ctx, purserdb.EnsurePrepaidBalanceRowParams{
		TenantID: tenantID,
		Currency: currency,
	}); err != nil {
		return 0, err
	}

	newBalance, err := queries.AddPrepaidBalance(ctx, purserdb.AddPrepaidBalanceParams{
		AmountCents: amountCents,
		TenantID:    tenantID,
		Currency:    currency,
	})
	if err != nil {
		return 0, err
	}
	if _, err := standing.SettleTx(ctx, tx); err != nil {
		return 0, err
	}
	if _, err := queries.SetBalanceTransactionResult(ctx, purserdb.SetBalanceTransactionResultParams{
		BalanceAfterCents: newBalance,
		ID:                transactionID,
	}); err != nil {
		return 0, err
	}
	// Only the first credit of a settlement reaches this point; a replay
	// returned above through the existing balance transaction.
	credited, err := topupCreditedEvent(tenantID, nonceID, amountCents, currency)
	if err != nil {
		return 0, err
	}
	if err := billingevents.Enqueue(ctx, tx, credited); err != nil {
		return 0, err
	}
	return newBalance, nil
}

func (h *X402Handler) x402BalanceTransactionExists(ctx context.Context, tenantID, nonceID, referenceType, transactionType string) (bool, error) {
	return purserdb.New(h.db).X402BalanceTransactionExists(ctx, purserdb.X402BalanceTransactionExistsParams{
		TenantID: tenantID, ReferenceID: nonceID,
		ReferenceType:   sql.NullString{String: referenceType, Valid: referenceType != ""},
		TransactionType: transactionType,
	})
}

func (h *X402Handler) getCurrentBalance(ctx context.Context, tenantID, currency string) (int64, error) {
	balance, err := purserdb.New(h.db).GetX402CurrentBalance(ctx, purserdb.GetX402CurrentBalanceParams{
		TenantID: tenantID,
		Currency: currency,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return balance, nil
}

// generateCryptoTopupInvoice records VAT when confirmed crypto credit is issued;
// later usage consumes that already-invoiced credit without another VAT event.
func (h *X402Handler) generateCryptoTopupInvoice(ctx context.Context, tenantID string, amountEurCents int64, referenceType, referenceID, clientIP, networkName string) (string, error) {
	existing, existingErr := purserdb.New(h.db).GetExistingCryptoTaxDocumentNumber(ctx, purserdb.GetExistingCryptoTaxDocumentNumberParams{TenantID: tenantID, DocumentReferenceType: referenceType, DocumentReferenceID: referenceID})
	if existingErr == nil {
		return existing, nil
	}
	if !errors.Is(existingErr, sql.ErrNoRows) {
		return "", fmt.Errorf("check existing crypto document: %w", existingErr)
	}
	taxSnapshot, err := h.loadCryptoTaxSnapshot(ctx, tenantID, referenceType, referenceID)
	if err != nil {
		return "", fmt.Errorf("load crypto tax snapshot: %w", err)
	}
	documentKind, profile := taxSnapshot.DocumentKind, taxSnapshot.Profile
	if profile.TaxAssessment != nil && profile.TaxAssessment.PolicyVersion == billing.CurrentCryptoTopupTaxPolicy {
		return "", fmt.Errorf("exclusive crypto advance document was not committed with its balance credit")
	}
	supplier := DocumentSupplier{Name: h.supplierName, Address: h.supplierAddress, VATNumber: h.supplierVAT, RegistrationNumber: h.supplierRegistration}
	supplierCountry := h.supplierCountry
	if profile.TaxAssessment != nil {
		supplier = profile.TaxAssessment.Supplier
		supplierCountry = profile.TaxAssessment.SupplierCountry
	}
	if supplier.Name == "" || supplier.Address == "" || supplier.VATNumber == "" || supplier.RegistrationNumber == "" || !countries.IsValid(supplierCountry) {
		return "", fmt.Errorf("supplier information not configured for x402 invoicing")
	}
	if documentKind == "full" && !profile.Complete() {
		return "", fmt.Errorf("full crypto invoice requires the complete profile captured before payment")
	}

	// Use the accepted assessment; legacy quotes retain their explicitly versioned policy.
	var vatDecision vatDecision
	policyRef := legacyCryptoTopupTaxPolicyRef
	confirmedAt := taxSnapshot.ConfirmedAt
	if confirmedAt.IsZero() {
		return "", billingtax.Review("payment_confirmation_time_required", "The received payment requires review of its original confirmation time before issuing its tax document")
	}
	vatDecision, err = h.cryptoSettlementVATDecision(ctx, tenantID, profile, taxSnapshot.FXRateObservedAt, confirmedAt)
	if profile.TaxAssessment != nil {
		policyRef = profile.TaxAssessment.PolicyVersion
	}
	if err != nil {
		return "", err
	}
	vatRateBps, reverseCharge := vatDecision.RateBPS, vatDecision.ReverseCharge
	// The document states the amount paid in its original currency and the EUR
	// credit it issued, both at the quote's locked rate. VAT is extracted from
	// the EUR amount and, separately, from the original amount.
	document, err := taxSnapshot.FX.Scale(big.NewInt(amountEurCents), big.NewInt(taxSnapshot.FX.EURMinor))
	if err != nil {
		return "", fmt.Errorf("scale locked quote to credited amount: %w", err)
	}
	netEURCents, vatEURCents := extractVATInclusive(document.EURMinor, vatRateBps)
	netAmountCents, vatAmountCents := extractVATInclusive(document.OriginalMinor, vatRateBps)
	billingCountry := ""
	if address, addressErr := parseBillingAddress(profile.Address); addressErr == nil {
		billingCountry = countries.Normalize(address.Country)
	}
	ipCountry := h.getCountryFromIP(clientIP)
	if profile.TaxAssessment != nil {
		ipCountry = profile.TaxAssessment.IPCountry
	}
	evidenceStatus, evidenceConflict := cryptoEvidenceStatus(billingCountry, ipCountry)
	taxValidationStatus := "standard_vat"
	if profile.TaxAssessment != nil && !billingtax.IsEU(vatDecision.Country) {
		taxValidationStatus = "reviewed_foreign_tax"
	}
	if profile.TaxAssessment == nil && !billingtax.IsEU(vatDecision.Country) && vatDecision.RateBPS == 0 {
		taxValidationStatus = "legacy_review"
	}
	if reverseCharge {
		taxValidationStatus = "reverse_charge"
	} else if vatDecision.VIESValidated {
		taxValidationStatus = "vies_valid_domestic"
	}

	reviewRequired := vatDecision.Verification.Mode == "outage_grace" || (profile.TaxAssessment != nil && profile.TaxAssessment.VATValidationMode == "outage_grace")
	customerProfile := profile
	customerProfile.TaxAssessment = nil
	assessmentJSON, encodeErr := json.Marshal(map[string]any{
		"policy_version": policyRef, "quoted_assessment": profile.TaxAssessment,
		"customer_profile": customerProfile, "confirmed_decision": vatDecision,
		"supplier": supplier, "tax_point": confirmedAt, "legacy": profile.TaxAssessment == nil,
		"legacy_vat_validation": vatDecision.Verification.Snapshot, "review_required": reviewRequired,
	})
	if encodeErr != nil {
		return "", fmt.Errorf("encode crypto document assessment: %w", encodeErr)
	}
	addressSnapshot := profile.Address
	if len(addressSnapshot) == 0 {
		addressSnapshot = json.RawMessage(`{}`)
	}
	customerSnapshot, encodeErr := json.Marshal(map[string]any{"name": profile.Name, "email": profile.Email, "company": profile.Company, "vat_number": profile.VATNumber, "address": addressSnapshot, "customer_type": profile.CustomerType})
	if encodeErr != nil {
		return "", fmt.Errorf("encode accepted crypto customer: %w", encodeErr)
	}
	lockKey := tenantID + ":" + referenceType + ":" + strings.ToLower(referenceID)
	snapshotDocumentKind := documentKind
	var invoiceNumber string
	err = database.WithRetryablePostgresTx(ctx, h.db, nil, func(invoiceTx *sql.Tx) error {
		documentKind = snapshotDocumentKind
		queries := purserdb.New(invoiceTx)
		if lockErr := queries.AcquireCryptoTaxDocumentLock(ctx, lockKey); lockErr != nil {
			return fmt.Errorf("lock crypto tax-document reference: %w", lockErr)
		}

		existingInvoice, err := queries.GetExistingCryptoTaxDocumentNumber(ctx, purserdb.GetExistingCryptoTaxDocumentNumberParams{
			TenantID: tenantID, DocumentReferenceType: referenceType, DocumentReferenceID: referenceID,
		})
		if err == nil {
			invoiceNumber = existingInvoice
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("check existing crypto tax document: %w", err)
		}

		prefix := "SI"
		var invoiceSequence int64
		if documentKind == "full" {
			prefix = "INV"
			invoiceSequence, err = queries.NextCryptoInvoiceNumber(ctx)
		} else {
			invoiceSequence, err = queries.NextSimplifiedInvoiceNumber(ctx)
		}
		if err != nil {
			return fmt.Errorf("allocate crypto tax-document number: %w", err)
		}

		if reverseCharge {
			prefix = "B2B"
			documentKind = "full"
		}
		invoiceNumber = fmt.Sprintf("%s-%010d", prefix, invoiceSequence)
		nullable := func(value string) sql.NullString {
			return sql.NullString{String: value, Valid: value != ""}
		}
		if documentKind == "full" {
			err = queries.InsertCryptoTopupInvoice(ctx, purserdb.InsertCryptoTopupInvoiceParams{
				InvoiceNumber: invoiceNumber, TenantID: tenantID, ReferenceType: referenceType, ReferenceID: referenceID,
				GrossAmountCents: document.OriginalMinor, NetAmountCents: netAmountCents, VatAmountCents: vatAmountCents,
				VatRateBps: int32(vatRateBps), VatRateSource: nullable(vatDecision.Source),
				VatRateTableCheckedOn: vatDecision.CheckedOn, VatRateEffectiveFrom: vatDecision.EffectiveFrom,
				TaxValidationStatus: taxValidationStatus, Currency: document.OriginalCurrency, AmountEurCents: document.EURMinor,
				NetEurCents: netEURCents, VatEurCents: vatEURCents,
				FxUnitsPerEur: document.UnitsText(), FxReferenceDate: document.ReferenceDate,
				FxRateSource:      nullable(taxSnapshot.FXRateSource),
				FxRateObservedAt:  sql.NullTime{Time: taxSnapshot.FXRateObservedAt, Valid: true},
				EvidenceIpCountry: nullable(ipCountry), EvidenceWalletNetwork: nullable(networkName),
				EvidenceBillingCountry: nullable(billingCountry), EvidenceStatus: evidenceStatus,
				EvidenceConflict: evidenceConflict, TaxPolicyRef: nullable(policyRef), TaxAssessment: assessmentJSON,
				SupplierName: supplier.Name, SupplierAddress: supplier.Address, SupplierVatNumber: supplier.VATNumber,
				SupplierRegistrationNumber: supplier.RegistrationNumber, ServiceDescription: "FrameWorks prepaid usage credit",
				ServiceQuantity: 1, ServiceDate: confirmedAt, CustomerEmail: profile.Email, CustomerName: profile.Name,
				CustomerCompany: nullable(profile.Company), CustomerAddress: profile.Address,
				CustomerVatNumber: nullable(profile.VATNumber), CustomerVatValidated: vatDecision.VIESValidated,
			})
		} else {
			err = queries.InsertSimplifiedCryptoTopupInvoice(ctx, purserdb.InsertSimplifiedCryptoTopupInvoiceParams{
				CustomerSnapshot: customerSnapshot,
				InvoiceNumber:    invoiceNumber, TenantID: tenantID, ReferenceType: referenceType, ReferenceID: referenceID,
				GrossAmountCents: document.OriginalMinor, NetAmountCents: netAmountCents, VatAmountCents: vatAmountCents,
				VatRateBps: int32(vatRateBps), VatRateSource: nullable(vatDecision.Source),
				VatRateTableCheckedOn: vatDecision.CheckedOn, VatRateEffectiveFrom: vatDecision.EffectiveFrom,
				TaxValidationStatus: taxValidationStatus, Currency: document.OriginalCurrency, AmountEurCents: document.EURMinor,
				NetEurCents: netEURCents, VatEurCents: vatEURCents,
				FxUnitsPerEur: document.UnitsText(), FxReferenceDate: document.ReferenceDate,
				FxRateSource:      nullable(taxSnapshot.FXRateSource),
				FxRateObservedAt:  sql.NullTime{Time: taxSnapshot.FXRateObservedAt, Valid: true},
				EvidenceIpCountry: nullable(ipCountry), EvidenceWalletNetwork: nullable(networkName),
				EvidenceBillingCountry: nullable(billingCountry), EvidenceStatus: evidenceStatus,
				EvidenceConflict: evidenceConflict, TaxPolicyRef: nullable(policyRef), TaxAssessment: assessmentJSON,
				SupplierName: supplier.Name, SupplierAddress: supplier.Address, SupplierVatNumber: supplier.VATNumber,
				SupplierRegistrationNumber: nullable(supplier.RegistrationNumber),
				ServiceDescription:         nullable("FrameWorks prepaid usage credit"),
				ServiceQuantity:            sql.NullInt32{Int32: 1, Valid: true},
				ServiceDate:                confirmedAt,
			})
		}

		if err != nil {
			return fmt.Errorf("failed to insert crypto tax document: %w", err)
		}
		return nil
	})
	if err != nil {
		return "", err
	}

	return invoiceNumber, nil
}

func cryptoEvidenceStatus(billingCountry, ipCountry string) (string, bool) {
	billingCountry = countries.Normalize(billingCountry)
	ipCountry = countries.Normalize(ipCountry)
	switch {
	case billingCountry != "" && ipCountry != "" && billingCountry == ipCountry:
		return "complete", false
	case billingCountry != "" && ipCountry != "":
		return "conflict", true
	case billingCountry != "" || ipCountry != "":
		return "single_source", false
	default:
		return "missing", false
	}
}

// extractVATInclusive splits an integer-cent VAT-inclusive gross amount using
// gross * rate / (100% + rate), rounded half-up to the nearest cent.
func extractVATInclusive(grossCents int64, rateBps int) (netCents, vatCents int64) {
	if grossCents <= 0 || rateBps <= 0 {
		return grossCents, 0
	}
	denominator := int64(10_000 + rateBps)
	vatCents = (grossCents*int64(rateBps) + denominator/2) / denominator
	return grossCents - vatCents, vatCents
}

// finalizeConfirmedSettlementEffects applies the post-credit accounting work
// for either the request path or the background reconciler. Invoice creation
// is reference-idempotent and the rollup marker is locked with the rollup
// update, so concurrent callers cannot double-count a confirmed settlement.
func (h *X402Handler) finalizeConfirmedSettlementEffects(ctx context.Context, row SettlementRow) string {
	if row.Status != "confirmed" || row.ID == "" || row.TxHash == "" || row.Network == "" || row.TenantID == "" {
		return ""
	}

	invoiceNumber, err := h.generateCryptoTopupInvoice(ctx, row.TenantID, row.AmountCents, "x402_payment", row.TxHash, row.ClientIP, row.Network)
	if err != nil {
		recordCryptoAccountingAnomaly(ctx, h.db, h.logger, row.TenantID,
			"tax_document_missing", row.Network, "x402_payment", row.TxHash,
			row.AmountCents, err.Error(), map[string]any{"nonce_id": row.ID})
		h.logger.WithError(err).WithFields(logging.Fields{
			"nonce_id": row.ID,
			"tx_hash":  row.TxHash,
		}).Error("Failed to ensure x402 crypto tax document")
	} else {
		resolveCryptoAccountingAnomaly(ctx, h.db, h.logger,
			"tax_document_missing", "x402_payment", row.TxHash, "tax document created")
	}

	applied, rollupErr := h.applyX402RollupOnce(ctx, row.TenantID, row.ID, row.TxHash, row.AmountCents)
	if rollupErr != nil {
		h.logger.WithError(rollupErr).WithField("nonce_id", row.ID).Error("Failed to apply x402 balance rollup")
	} else if applied {
		if h.commodoreClient != nil {
			if _, cacheErr := h.commodoreClient.InvalidateTenantCache(ctx, row.TenantID, "x402 balance top-up"); cacheErr != nil {
				h.logger.WithError(cacheErr).WithField("tenant_id", row.TenantID).Warn("Failed to invalidate tenant cache after x402 settlement")
			}
		}
	}
	return invoiceNumber
}

// applyX402RollupOnce adds a confirmed settlement to the tenant balance rollup
// and enqueues x402_settlement_confirmed in the same transaction. It reports
// applied=false when the rollup was already applied.
func (h *X402Handler) applyX402RollupOnce(ctx context.Context, tenantID, nonceID, txHash string, amountEurCents int64) (bool, error) {
	applied := false
	err := database.WithRetryablePostgresTx(ctx, h.db, nil, func(tx *sql.Tx) error {
		applied = false
		queries := purserdb.New(tx)
		settlement, err := queries.LockX402SettlementRollup(ctx, nonceID)
		if err != nil {
			return err
		}
		if settlement.TenantID != tenantID || settlement.AmountCents != amountEurCents || settlement.Status != "confirmed" {
			return fmt.Errorf("settlement identity changed while applying rollup")
		}
		if settlement.RollupAppliedAt.Valid && !settlement.RollupReversedAt.Valid {
			return nil
		}

		if err := queries.AddX402TenantBalanceRollup(ctx, purserdb.AddX402TenantBalanceRollupParams{
			TenantID: tenantID, AmountEurCents: amountEurCents,
		}); err != nil {
			return err
		}
		if err := queries.MarkX402RollupApplied(ctx, nonceID); err != nil {
			return err
		}
		if err := emitBillingEventTx(ctx, tx, eventX402SettlementConfirm, tenantID, "x402_nonce", txHash, &ipcpb.BillingEvent{
			Amount:   float64(amountEurCents) / 100,
			Currency: billing.LedgerCurrency,
			Status:   "confirmed",
		}); err != nil {
			return err
		}
		applied = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return applied, nil
}

func reverseX402RollupOnce(ctx context.Context, db *sql.DB, tenantID, nonceID string, amountEurCents int64) (bool, error) {
	reversed := false
	err := database.WithRetryablePostgresTx(ctx, db, nil, func(tx *sql.Tx) error {
		reversed = false
		queries := purserdb.New(tx)
		settlement, err := queries.LockX402SettlementRollup(ctx, nonceID)
		if err != nil {
			return err
		}
		if settlement.TenantID != tenantID || settlement.AmountCents != amountEurCents || settlement.Status != "failed" {
			return fmt.Errorf("settlement identity changed while reversing rollup")
		}
		if !settlement.RollupAppliedAt.Valid || settlement.RollupReversedAt.Valid {
			return nil
		}

		rows, err := queries.SubtractX402TenantBalanceRollup(ctx, purserdb.SubtractX402TenantBalanceRollupParams{
			AmountEurCents: amountEurCents, TenantID: tenantID,
		})
		if err != nil {
			return err
		}
		if rows != 1 {
			return fmt.Errorf("x402 rollup is missing or inconsistent")
		}
		if err := queries.MarkX402RollupReversed(ctx, nonceID); err != nil {
			return err
		}
		reversed = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return reversed, nil
}

// Helper functions

func (h *X402Handler) quorumSource() quorumSource {
	return quorumSource{rpc: h.rpc, logger: h.logger, chains: &h.chains}
}

// checkNonceUsed reports whether the owner's authorization was used on chain.
func (h *X402Handler) checkNonceUsed(ctx context.Context, network NetworkConfig, owner, nonce string) (bool, error) {
	return quorumAuthorizationState(ctx, h.quorumSource(), network, owner, nonce)
}

func (h *X402Handler) getUSDCBalance(ctx context.Context, network NetworkConfig, address string) (*big.Int, error) {
	// balanceOf(address) returns (uint256)
	methodID := keccak256([]byte("balanceOf(address)"))[0:4]
	addrBytes, err := padAddress(address)
	if err != nil {
		return nil, fmt.Errorf("address: %w", err)
	}
	callData := append(methodID, addrBytes...)

	var result string
	err = h.rpc.Call(ctx, network, "eth_call", []any{
		map[string]string{
			"to":   network.USDCContract,
			"data": "0x" + hex.EncodeToString(callData),
		},
		"latest",
	}, &result)
	if err != nil {
		return nil, err
	}

	balance, err := parseRPCQuantity(result)
	if err != nil {
		return nil, fmt.Errorf("invalid USDC balance result: %w", err)
	}
	return balance, nil
}

func (h *X402Handler) getNonce(ctx context.Context, network NetworkConfig, address string) (uint64, error) {
	var result string
	err := h.rpc.Call(ctx, network, "eth_getTransactionCount", []any{address, "pending"}, &result)
	if err != nil {
		return 0, err
	}
	nonce, err := parseRPCQuantity(result)
	if err != nil || !nonce.IsUint64() {
		return 0, fmt.Errorf("invalid pending nonce result")
	}
	return nonce.Uint64(), nil
}

func (h *X402Handler) getGasPrice(ctx context.Context, network NetworkConfig) (*big.Int, error) {
	var result string
	err := h.rpc.Call(ctx, network, "eth_gasPrice", []any{}, &result)
	if err != nil {
		return nil, err
	}
	gasPrice, err := parseRPCQuantity(result)
	if err != nil || gasPrice.Sign() <= 0 {
		return nil, fmt.Errorf("invalid gas price result")
	}
	return gasPrice, nil
}

func (h *X402Handler) getPriorityFee(ctx context.Context, network NetworkConfig) (*big.Int, error) {
	var result string
	err := h.rpc.Call(ctx, network, "eth_maxPriorityFeePerGas", []any{}, &result)
	if err != nil {
		return nil, err
	}
	priorityFee, err := parseRPCQuantity(result)
	if err != nil {
		return nil, fmt.Errorf("invalid priority fee result")
	}
	return priorityFee, nil
}

func parseRPCQuantity(value string) (*big.Int, error) {
	trimmed := strings.TrimSpace(value)
	if !strings.HasPrefix(trimmed, "0x") || len(trimmed) <= 2 {
		return nil, fmt.Errorf("expected 0x-prefixed hexadecimal quantity")
	}
	quantity, ok := new(big.Int).SetString(trimmed[2:], 16)
	if !ok || quantity.Sign() < 0 {
		return nil, fmt.Errorf("invalid hexadecimal quantity")
	}
	return quantity, nil
}

// simulateTransfer runs eth_call to verify the transfer will succeed before submitting
func (h *X402Handler) simulateTransfer(ctx context.Context, network NetworkConfig, callData []byte) error {
	var result string
	err := h.rpc.Call(ctx, network, "eth_call", []any{
		map[string]string{
			"to":   network.USDCContract,
			"data": "0x" + hex.EncodeToString(callData),
		},
		"latest",
	}, &result)
	if err != nil {
		return err
	}
	// eth_call succeeded - transaction should work
	return nil
}

type vatDecision = billingtax.RetainedDecision

type billingAddress struct {
	Street     string `json:"street"`
	City       string `json:"city"`
	PostalCode string `json:"postal_code"`
	Country    string `json:"country"`
}

func parseBillingAddress(raw []byte) (billingAddress, error) {
	var addr billingAddress
	if err := json.Unmarshal(raw, &addr); err != nil {
		return billingAddress{}, err
	}
	return addr, nil
}

func (h *X402Handler) getVATDecisionForProfile(ctx context.Context, tenant string, profile BillingProfile, clientIP string, at time.Time) (vatDecision, error) {
	return (&taxAssessor{db: h.taxDatabase(), supplierCountry: h.supplierCountry}).assess(ctx, tenant, profile, clientIP, h.getCountryFromIP(clientIP), billingtax.Checkout, at)
}

type cryptoTaxSnapshot struct {
	DocumentKind     string
	Profile          CryptoBillingProfile
	FX               fx.Record
	FXRateSource     string
	FXRateObservedAt time.Time
	ConfirmedAt      time.Time
}

func (h *X402Handler) loadCryptoTaxSnapshot(ctx context.Context, tenantID, referenceType, referenceID string) (cryptoTaxSnapshot, error) {
	var snapshot cryptoTaxSnapshot
	var raw []byte
	var record *fx.Record
	var recordErr error
	var err error
	switch referenceType {
	case "x402_payment":
		row, queryErr := purserdb.New(h.taxDatabase()).GetX402TaxSnapshot(ctx, purserdb.GetX402TaxSnapshotParams{
			TenantID: tenantID, TxHash: sql.NullString{String: referenceID, Valid: true},
		})
		err = queryErr
		snapshot.DocumentKind, raw, snapshot.FXRateObservedAt = row.TaxDocumentKind, row.TaxProfileSnapshot, row.CreatedAt
		snapshot.ConfirmedAt = row.PaymentConfirmedAt.Time
		record, recordErr = storedFXRecord(row.OriginalAmountCents, row.OriginalCurrency, row.EurAmountCents, row.FxUnitsPerEur, row.FxSource, row.FxReferenceDate)
		snapshot.FXRateSource = "European Central Bank reference rate locked by x402 quote"
	case "crypto_payment":
		row, queryErr := purserdb.New(h.taxDatabase()).GetCryptoWalletTaxSnapshot(ctx, purserdb.GetCryptoWalletTaxSnapshotParams{
			TenantID: tenantID, TxHash: sql.NullString{String: referenceID, Valid: true},
		})
		err = queryErr
		snapshot.DocumentKind, raw = row.TaxDocumentKind, row.TaxProfileSnapshot
		snapshot.ConfirmedAt = row.PaymentConfirmedAt.Time
		if row.QuotedAt.Valid {
			snapshot.FXRateObservedAt = row.QuotedAt.Time
		}
		record, recordErr = storedFXRecord(row.OriginalAmountCents, row.OriginalCurrency, row.EurAmountCents, row.FxUnitsPerEur, row.FxSource, row.FxReferenceDate)
		snapshot.FXRateSource = "European Central Bank reference rate locked by deposit quote"
	default:
		return cryptoTaxSnapshot{}, fmt.Errorf("unsupported crypto payment reference type %q", referenceType)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return cryptoTaxSnapshot{}, fmt.Errorf("immutable crypto tax snapshot not found: %w", err)
	}
	if err != nil {
		return cryptoTaxSnapshot{}, err
	}
	if recordErr != nil {
		return cryptoTaxSnapshot{}, recordErr
	}
	if record == nil || record.EURMinor <= 0 || record.OriginalMinor <= 0 {
		return cryptoTaxSnapshot{}, fmt.Errorf("locked quote has no FX fields")
	}
	snapshot.FX = *record
	if err := json.Unmarshal(raw, &snapshot.Profile); err != nil {
		return cryptoTaxSnapshot{}, fmt.Errorf("decode crypto tax profile snapshot: %w", err)
	}
	if snapshot.DocumentKind != "simplified" && snapshot.DocumentKind != "full" {
		return cryptoTaxSnapshot{}, fmt.Errorf("invalid crypto tax document kind %q", snapshot.DocumentKind)
	}
	if snapshot.FXRateObservedAt.IsZero() {
		return cryptoTaxSnapshot{}, fmt.Errorf("locked quote rate is missing its observation time")
	}
	return snapshot, nil
}

// CryptoDocumentRequirement determines whether a payment can use the
// customer-anonymous simplified document path before any payment instruction
// is exposed or settled.
type CryptoDocumentRequirement struct {
	NeedsFullDocument       bool
	HasVATClaim             bool
	RequiresCompleteProfile bool
	DocumentKind            string
	Profile                 CryptoBillingProfile
	RequiresCustomerType    bool
	RequiresBillingCountry  bool
}

type BillingProfile = billingtax.BillingProfile

// CryptoBillingProfile names the customer snapshot carried by legacy crypto APIs.
type CryptoBillingProfile = billingtax.BillingProfile

// GetCryptoDocumentRequirement applies the EUR 100 simplified-invoice ceiling
// and treats a submitted VAT number as an explicit B2B/full-invoice claim.
func (h *X402Handler) GetCryptoDocumentRequirement(ctx context.Context, tenantID string, amountEurCents int64, clientIP string) (CryptoDocumentRequirement, error) {
	if amountEurCents <= 0 {
		return CryptoDocumentRequirement{}, fmt.Errorf("positive EUR payment amount required")
	}
	row, err := purserdb.New(h.db).GetCryptoDocumentBillingProfile(ctx, tenantID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return CryptoDocumentRequirement{}, err
	}
	hasVATClaim := row.TaxID.Valid && strings.TrimSpace(row.TaxID.String) != ""
	needsFullDocument := amountEurCents > 10_000 || hasVATClaim || row.CustomerType == "business"
	documentKind := "simplified"
	if needsFullDocument {
		documentKind = "full"
	}
	profile := CryptoBillingProfile{
		CustomerType: row.CustomerType,
		Email:        strings.TrimSpace(row.BillingEmail.String),
		Name:         strings.TrimSpace(row.BillingName.String),
		Company:      strings.TrimSpace(row.BillingCompany.String),
		VATNumber:    strings.TrimSpace(row.TaxID.String),
		Address:      append(json.RawMessage(nil), row.BillingAddress...),
	}
	if effective := profile.EffectiveCustomerType(); effective != "" {
		profile.CustomerType = effective
	}
	address, addressErr := parseBillingAddress(profile.Address)
	requiresCountry := addressErr != nil || !countries.IsValid(address.Country)
	requiresType := (profile.CustomerType == "" || profile.CustomerType == "unspecified") && !hasVATClaim
	if hasVATClaim && !requiresCountry && billingtax.IsEU(address.Country) {
		if canonical, err := billingtax.CanonicalVATNumber(address.Country, profile.VATNumber); err == nil {
			profile.VATNumber = canonical
		}
	}
	if !requiresType && !requiresCountry && countries.IsValid(h.supplierCountry) && (!needsFullDocument || profile.Complete()) {
		at := time.Now().UTC()
		decision, err := h.getVATDecisionForProfile(ctx, tenantID, profile, clientIP, at)
		if err != nil {
			return CryptoDocumentRequirement{}, err
		}
		profile.TaxAssessment = &CryptoTaxAssessment{PolicyVersion: frozenCryptoTaxPolicy, AssessedAt: at, SupplierCountry: h.supplierCountry,
			Supplier: DocumentSupplier{Name: h.supplierName, Address: h.supplierAddress, VATNumber: h.supplierVAT, RegistrationNumber: h.supplierRegistration},
			Decision: decision, IPCountry: h.getCountryFromIP(clientIP)}
		if decision.VIESValidated {
			if len(decision.Verification.Snapshot) == 0 {
				return CryptoDocumentRequirement{}, billingtax.Review("vat_validation_unavailable", "VAT evidence could not be retained; retry before paying")
			}
			profile.TaxAssessment.VATValidation = append(json.RawMessage(nil), decision.Verification.Snapshot...)
			profile.TaxAssessment.VATValidationMode = decision.Verification.Mode
		}

	}
	return CryptoDocumentRequirement{
		NeedsFullDocument:       needsFullDocument,
		HasVATClaim:             hasVATClaim,
		RequiresCompleteProfile: (needsFullDocument && !profile.Complete()) || requiresCountry || requiresType,
		DocumentKind:            documentKind,
		Profile:                 profile,
		RequiresCustomerType:    requiresType,
		RequiresBillingCountry:  requiresCountry,
	}, nil
}

func isBillingDetailsComplete(billingEmail sql.NullString, billingAddress []byte) bool {
	if !billingEmail.Valid || strings.TrimSpace(billingEmail.String) == "" {
		return false
	}
	if len(billingAddress) == 0 {
		return false
	}
	addr, err := parseBillingAddress(billingAddress)
	if err != nil {
		return false
	}
	return strings.TrimSpace(addr.Street) != "" && strings.TrimSpace(addr.City) != "" && strings.TrimSpace(addr.PostalCode) != "" && countries.IsValid(addr.Country)
}

func (h *X402Handler) getCountryFromIP(clientIP string) string {
	if h.countryFromIP != nil {
		return countries.Normalize(h.countryFromIP(clientIP))
	}
	if h.geoipReader != nil {
		if geo := h.geoipReader.Lookup(clientIP); geo != nil && geo.CountryCode != "" {
			return countries.Normalize(geo.CountryCode)
		}
	}
	return ""
}

func (h *X402Handler) signDynamicFeeTransaction(nonce uint64, to string, value *big.Int, gasLimit uint64, maxFeePerGas *big.Int, maxPriorityFeePerGas *big.Int, data []byte, chainId *big.Int) ([]byte, error) {
	if h.gasWalletPrivKey == "" {
		return nil, fmt.Errorf("gas wallet private key not configured")
	}

	// Parse private key (strip 0x prefix if present)
	privKeyHex := strings.TrimPrefix(h.gasWalletPrivKey, "0x")
	privKey, err := crypto.HexToECDSA(privKeyHex)
	if err != nil {
		return nil, fmt.Errorf("invalid gas wallet private key: %w", err)
	}

	// Build transaction
	toAddr := common.HexToAddress(to)
	tx := types.NewTx(&types.DynamicFeeTx{
		ChainID:   chainId,
		Nonce:     nonce,
		To:        &toAddr,
		Value:     value,
		Gas:       gasLimit,
		GasFeeCap: maxFeePerGas,
		GasTipCap: maxPriorityFeePerGas,
		Data:      data,
	})

	signer := types.NewLondonSigner(chainId)
	signedTx, err := types.SignTx(tx, signer, privKey)
	if err != nil {
		return nil, fmt.Errorf("failed to sign transaction: %w", err)
	}

	// Encode to RLP bytes
	return signedTx.MarshalBinary()
}

// Utility functions

func keccak256(data ...[]byte) []byte {
	hasher := sha3.NewLegacyKeccak256()
	for _, d := range data {
		hasher.Write(d)
	}
	return hasher.Sum(nil)
}

func padAddress(addr string) ([]byte, error) {
	addrBytes, err := hex.DecodeString(strings.TrimPrefix(addr, "0x"))
	if err != nil {
		return nil, fmt.Errorf("invalid address hex %q: %w", addr, err)
	}
	if len(addrBytes) != 20 {
		return nil, fmt.Errorf("address must be 20 bytes, got %d", len(addrBytes))
	}
	padded := make([]byte, 32)
	copy(padded[12:], addrBytes)
	return padded, nil
}

func padUint256(value string) ([]byte, error) {
	v, ok := new(big.Int).SetString(value, 10)
	if !ok {
		return nil, fmt.Errorf("invalid uint256 %q", value)
	}
	if v.Sign() < 0 {
		return nil, fmt.Errorf("uint256 cannot be negative: %q", value)
	}
	if v.BitLen() > 256 {
		return nil, fmt.Errorf("uint256 overflow: %q", value)
	}
	padded := make([]byte, 32)
	v.FillBytes(padded)
	return padded, nil
}

func padUint8(v uint8) []byte {
	padded := make([]byte, 32)
	padded[31] = v
	return padded
}

func padBytes32(value string) ([]byte, error) {
	// nonce is already bytes32 as hex string
	b, err := hex.DecodeString(strings.TrimPrefix(value, "0x"))
	if err != nil {
		return nil, fmt.Errorf("invalid bytes32 hex %q: %w", value, err)
	}
	if len(b) != 32 {
		return nil, fmt.Errorf("bytes32 must be exactly 32 bytes, got %d", len(b))
	}
	return b, nil
}

func padBytes32Bytes(b []byte) []byte {
	padded := make([]byte, 32)
	copy(padded[32-len(b):], b)
	return padded
}

func parseUint256String(s string) (*big.Int, error) {
	v := new(big.Int)
	_, ok := v.SetString(s, 10)
	if !ok || v.Sign() < 0 || v.BitLen() > 256 {
		return nil, fmt.Errorf("invalid uint256: %s", s)
	}
	return v, nil
}

// ecrecover recovers the signer address from a signature using go-ethereum/crypto
func ecrecover(hash []byte, r, s *big.Int, v byte) (string, error) {
	// Build signature bytes: r (32) + s (32) + recovery id (1)
	sig := make([]byte, 65)
	r.FillBytes(sig[0:32])
	s.FillBytes(sig[32:64])

	// Ethereum recovery id is 0 or 1 (not 27 or 28)
	recoveryID := v
	if recoveryID >= 27 {
		recoveryID -= 27
	}
	if recoveryID > 1 {
		return "", fmt.Errorf("invalid recovery id: %d", v)
	}
	if !crypto.ValidateSignatureValues(recoveryID, r, s, true) {
		return "", fmt.Errorf("invalid or non-canonical signature values")
	}
	sig[64] = recoveryID

	// Recover public key
	pubKey, err := crypto.Ecrecover(hash, sig)
	if err != nil {
		return "", fmt.Errorf("ecrecover failed: %w", err)
	}

	// Convert to address (last 20 bytes of keccak256(pubKey[1:]))
	// go-ethereum provides a helper for this
	pubKeyECDSA, err := crypto.UnmarshalPubkey(pubKey)
	if err != nil {
		return "", fmt.Errorf("failed to unmarshal pubkey: %w", err)
	}

	addr := crypto.PubkeyToAddress(*pubKeyECDSA)
	return strings.ToLower(addr.Hex()), nil
}

// Types for internal use

// X402PaymentPayload represents the x402 payment data from client
type X402PaymentPayload struct {
	X402Version          int                       `json:"x402Version"`
	Scheme               string                    `json:"scheme"`
	Network              string                    `json:"network"`
	Payload              *X402ExactPayload         `json:"payload"`
	Accepted             *X402AcceptedRequirements `json:"accepted,omitempty"`
	CanonicalPayloadJSON []byte                    `json:"-"`
	QuoteID              string                    `json:"-"`
}

type X402AcceptedRequirements struct {
	Scheme            string `json:"scheme"`
	Network           string `json:"network"`
	Asset             string `json:"asset"`
	Amount            string `json:"amount"`
	PayTo             string `json:"payTo"`
	MaxTimeoutSeconds int    `json:"maxTimeoutSeconds"`
	ExtraJSON         []byte `json:"-"`
}

// X402ExactPayload contains the signature and authorization details
type X402ExactPayload struct {
	Signature     string             `json:"signature"`
	Authorization *X402Authorization `json:"authorization"`
}

// X402Authorization contains the EIP-3009 authorization parameters
type X402Authorization struct {
	From        string `json:"from"`
	To          string `json:"to"`
	Value       string `json:"value"`
	ValidAfter  string `json:"validAfter"`
	ValidBefore string `json:"validBefore"`
	Nonce       string `json:"nonce"`
}

// VerifyResult contains the result of payment verification
type VerifyResult struct {
	Valid                  bool
	Error                  string
	PayerAddress           string
	AmountCents            int64 // Ledger currency (EUR) cents
	IsAuthOnly             bool  // Retained for wire compatibility; always false
	RequiresBillingDetails bool
}

// SettleResult contains the result of payment settlement
type SettleResult struct {
	Success          bool
	Error            string
	IsAuthOnly       bool   // Retained for wire compatibility; always false
	PayerAddress     string // Wallet address of payer (from authorization signature)
	TxHash           string
	CreditedCents    int64
	Currency         string
	NewBalanceCents  int64
	InvoiceNumber    string
	SettlementStatus string
	ErrorCode        string
	Network          string
}
