package handlers

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"frameworks/api_billing/internal/database/purserdb"
	"frameworks/api_billing/internal/fx"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/billing"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"

	"github.com/btcsuite/btcd/btcutil/hdkeychain"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"golang.org/x/crypto/sha3"
)

// HDWallet handles address derivation from extended public key (xpub).
// Private keys NEVER touch the server - only the xpub is stored.
// Sweep operations happen offline with the master seed.
type HDWallet struct {
	db     *sql.DB
	logger logging.Logger
}

// NewHDWallet creates a new HD wallet manager
func NewHDWallet(database *sql.DB, log logging.Logger) *HDWallet {
	return &HDWallet{
		db:     database,
		logger: log,
	}
}

// pubkeyToEthAddress converts an uncompressed public key to an Ethereum address.
// Algorithm: keccak256(pubkey_bytes)[12:32] formatted as 0x-prefixed hex
func pubkeyToEthAddress(pubkeyUncompressed []byte) string {
	// Uncompressed pubkey is 65 bytes: 0x04 + 32-byte X + 32-byte Y
	// For address derivation, we hash only X+Y (64 bytes), not the 0x04 prefix
	if len(pubkeyUncompressed) != 65 || pubkeyUncompressed[0] != 0x04 {
		return ""
	}

	// Keccak256 hash of X+Y coordinates
	hasher := sha3.NewLegacyKeccak256()
	hasher.Write(pubkeyUncompressed[1:]) // Skip 0x04 prefix
	hash := hasher.Sum(nil)

	// Last 20 bytes = Ethereum address
	address := hash[12:32]
	return "0x" + hex.EncodeToString(address)
}

// DeriveAddressFromXpub derives an Ethereum address from an extended public key.
// The xpub should be at path m/44'/60'/0'/0 (BIP44 external chain for Ethereum).
// We derive child key at index: xpub/{index} → address
func DeriveAddressFromXpub(xpub string, index uint32) (string, error) {
	// Parse the extended public key
	extKey, err := hdkeychain.NewKeyFromString(xpub)
	if err != nil {
		return "", fmt.Errorf("invalid xpub: %w", err)
	}

	// Ensure this is a public key (not a private key)
	if extKey.IsPrivate() {
		return "", fmt.Errorf("expected xpub but got xprv - never store private keys on server")
	}

	// Derive child key at index (non-hardened derivation from public key)
	childKey, err := extKey.Derive(index)
	if err != nil {
		return "", fmt.Errorf("failed to derive child key at index %d: %w", index, err)
	}

	// Get the public key
	pubKey, err := childKey.ECPubKey()
	if err != nil {
		return "", fmt.Errorf("failed to get public key: %w", err)
	}

	// Get uncompressed public key bytes (65 bytes: 0x04 + X + Y)
	pubkeyBytes := pubKey.SerializeUncompressed()

	// Convert to Ethereum address
	address := pubkeyToEthAddress(pubkeyBytes)
	if address == "" {
		return "", fmt.Errorf("failed to derive address from public key")
	}

	return address, nil
}

// GetNextDerivationIndex atomically gets and increments the next derivation index.
// Returns the index to use and the xpub.
func (hw *HDWallet) GetNextDerivationIndex() (uint32, string, error) {
	ctx := context.Background()
	// The index comes from UPDATE ... RETURNING on the committed wallet row, so
	// a replayed transaction re-allocates from committed state and an aborted
	// attempt consumes no index.
	var index uint32
	var xpub string
	err := database.WithRetryablePostgresTx(ctx, hw.db, nil, func(tx *sql.Tx) error {
		var allocErr error
		index, xpub, allocErr = hw.GetNextDerivationIndexTx(ctx, tx)
		return allocErr
	})
	if err != nil {
		return 0, "", err
	}

	return index, xpub, nil
}

// GetNextDerivationIndexTx atomically gets and increments the next derivation index within a transaction.
// Returns the index to use and the xpub.
func (hw *HDWallet) GetNextDerivationIndexTx(ctx context.Context, tx *sql.Tx) (uint32, string, error) {
	allocated, err := purserdb.New(tx).AllocateHDWalletDerivationIndex(ctx)

	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", fmt.Errorf("hd_wallet_state not initialized - run: INSERT INTO purser.hd_wallet_state (xpub) VALUES ('your-xpub')")
	}
	if err != nil {
		return 0, "", fmt.Errorf("failed to get next derivation index: %w", err)
	}

	return uint32(allocated.DerivationIndex), allocated.Xpub, nil
}

// GetNextNonZeroDerivationIndexTx allocates a derivation index within a transaction, skipping index 0.
func (hw *HDWallet) GetNextNonZeroDerivationIndexTx(ctx context.Context, tx *sql.Tx) (uint32, string, error) {
	for {
		index, xpub, err := hw.GetNextDerivationIndexTx(ctx, tx)
		if err != nil {
			return 0, "", err
		}
		if index != 0 {
			return index, xpub, nil
		}
	}
}

// EnsureState ensures the HD wallet state row exists.
// If no row exists, it will initialize with the provided xpub.
func (hw *HDWallet) EnsureState(ctx context.Context, xpub string) (bool, error) {
	queries := purserdb.New(hw.db)
	existing, err := queries.GetHDWalletXpub(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		if strings.TrimSpace(xpub) == "" {
			return false, fmt.Errorf("hd_wallet_state not initialized and HD_WALLET_XPUB not set")
		}
		err = queries.InitializeHDWalletState(ctx, xpub)
		if err != nil {
			return false, fmt.Errorf("failed to initialize hd_wallet_state: %w", err)
		}
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("failed to check hd_wallet_state: %w", err)
	}
	if strings.TrimSpace(xpub) != "" && strings.TrimSpace(existing) != strings.TrimSpace(xpub) {
		hw.logger.WithFields(logging.Fields{
			"existing_xpub": strings.TrimSpace(existing),
			"env_xpub":      strings.TrimSpace(xpub),
		}).Warn("HD wallet xpub mismatch; keeping existing database value")
	}
	return false, nil
}

// DepositAddressParams describes a request to allocate an HD-derived deposit
// address. Purpose drives which optional fields are required:
//   - "invoice"  → InvoiceID and Quote required.
//   - "prepaid"  → ExpectedAmountCents and Quote required.
type DepositAddressParams struct {
	TenantID  string
	Purpose   string // "invoice" | "prepaid"
	Asset     string // "ETH" | "USDC" | "LPT"
	Network   string // "ethereum" | "arbitrum" | "base" | "*-sepolia"
	ExpiresAt time.Time
	ClientIP  string // Trusted request IP retained for top-up tax evidence.

	InvoiceID           *string
	ExpectedAmountCents *int64

	Quote *DepositQuote
}

// DepositQuote is the locked quote persisted on a wallet row when the deposit
// address is created. The monitor compares the on-chain receipt against this
// quote, so invoice payments and prepaid top-ups use the same conversion path.
type DepositQuote struct {
	ExpectedAmountBaseUnits *big.Int        // Token base units the user must send (NOT NULL)
	QuotedPriceUSD          decimal.Decimal // USD per 1 whole token
	// FX values gross payment instructions on one ECB reference date.
	// The retained advance assessment separates VAT from spendable credit.
	FX                     fx.Record
	QuotedAt               time.Time
	QuoteSource            string // "chainlink" | "one_to_one"
	CreditedAmountCurrency string // always the EUR ledger currency
	TaxDocumentKind        string
	TaxProfile             CryptoBillingProfile
}

// GenerateDepositAddress allocates an HD-derived deposit address and inserts
// a crypto_wallets row. See DepositAddressParams for the shape.
func (hw *HDWallet) GenerateDepositAddress(p DepositAddressParams) (walletID string, address string, err error) {
	ctx := context.Background()
	err = database.WithRetryablePostgresTx(ctx, hw.db, nil, func(tx *sql.Tx) error {
		var generateErr error
		walletID, address, generateErr = hw.GenerateDepositAddressTx(ctx, tx, p)
		return generateErr
	})
	if err != nil {
		return "", "", err
	}

	return walletID, address, nil
}

// GenerateDepositAddressTx allocates an HD-derived deposit address in the caller's transaction.
func (hw *HDWallet) GenerateDepositAddressTx(ctx context.Context, tx *sql.Tx, p DepositAddressParams) (walletID string, address string, err error) {
	if p.Purpose != "invoice" && p.Purpose != "prepaid" {
		return "", "", fmt.Errorf("invalid purpose: %s", p.Purpose)
	}
	if p.Asset != "ETH" && p.Asset != "USDC" && p.Asset != "LPT" {
		return "", "", fmt.Errorf("invalid asset: %s (ETH, USDC, or LPT only)", p.Asset)
	}
	if p.Network == "" {
		return "", "", fmt.Errorf("network is required")
	}
	if p.Purpose == "invoice" && (p.InvoiceID == nil || *p.InvoiceID == "") {
		return "", "", fmt.Errorf("invoice_id required for invoice purpose")
	}
	if p.Quote == nil {
		return "", "", fmt.Errorf("quote required")
	}
	if p.Quote.ExpectedAmountBaseUnits == nil || p.Quote.ExpectedAmountBaseUnits.Sign() <= 0 {
		return "", "", fmt.Errorf("quote.ExpectedAmountBaseUnits must be positive")
	}
	if p.Quote.QuoteSource == "" {
		return "", "", fmt.Errorf("quote.QuoteSource required")
	}
	if p.Quote.CreditedAmountCurrency == "" {
		return "", "", fmt.Errorf("quote.CreditedAmountCurrency required")
	}
	if p.Quote.CreditedAmountCurrency != billing.LedgerCurrency {
		return "", "", fmt.Errorf("quote.CreditedAmountCurrency must be %s", billing.LedgerCurrency)
	}
	if p.Quote.FX.Source == "" || p.Quote.FX.EURMinor <= 0 || p.Quote.FX.OriginalMinor <= 0 {
		return "", "", fmt.Errorf("quote.FX with positive amounts required")
	}
	if p.Purpose == "prepaid" {
		if p.ExpectedAmountCents == nil || *p.ExpectedAmountCents <= 0 {
			return "", "", fmt.Errorf("expected_amount_cents required for prepaid purpose")
		}
	}

	derivationIndex, xpub, err := hw.GetNextNonZeroDerivationIndexTx(ctx, tx)
	if err != nil {
		return "", "", err
	}

	address, err = DeriveAddressFromXpub(xpub, derivationIndex)
	if err != nil {
		return "", "", fmt.Errorf("failed to derive address: %w", err)
	}
	address = strings.ToLower(address)
	walletID = uuid.New().String()

	var invoiceID sql.NullString
	if p.InvoiceID != nil {
		invoiceID = sql.NullString{String: *p.InvoiceID, Valid: true}
	}
	var expectedAmount sql.NullInt64
	if p.ExpectedAmountCents != nil {
		expectedAmount = sql.NullInt64{Int64: *p.ExpectedAmountCents, Valid: true}
	}
	clientIP := sql.NullString{}
	if strings.TrimSpace(p.ClientIP) != "" {
		clientIP = sql.NullString{String: strings.TrimSpace(p.ClientIP), Valid: true}
	}
	profileJSON, marshalErr := json.Marshal(p.Quote.TaxProfile)
	if marshalErr != nil {
		return "", "", fmt.Errorf("marshal crypto tax profile: %w", marshalErr)
	}
	queries := purserdb.New(tx)
	err = queries.CreateCryptoWallet(ctx, purserdb.CreateCryptoWalletParams{
		ID: walletID, TenantID: p.TenantID, Purpose: p.Purpose,
		InvoiceID: invoiceID, ExpectedAmountCents: expectedAmount,
		Asset: p.Asset, Network: p.Network, WalletAddress: address,
		DerivationIndex: int32(derivationIndex), DerivationXpub: xpub, ExpiresAt: p.ExpiresAt,
		ExpectedAmountBaseUnits: sql.NullString{String: p.Quote.ExpectedAmountBaseUnits.String(), Valid: true},
		QuotedPriceUsd:          sql.NullString{String: p.Quote.QuotedPriceUSD.String(), Valid: true},
		QuotedAt:                sql.NullTime{Time: p.Quote.QuotedAt, Valid: true},
		QuoteSource:             sql.NullString{String: p.Quote.QuoteSource, Valid: true},
		CreditedAmountCurrency:  sql.NullString{String: p.Quote.CreditedAmountCurrency, Valid: true},
		ClientIp:                clientIP, TaxDocumentKind: p.Quote.TaxDocumentKind, TaxProfileSnapshot: profileJSON,
		OriginalAmountCents: p.Quote.FX.OriginalMinor, OriginalCurrency: p.Quote.FX.OriginalCurrency,
		EurAmountCents: p.Quote.FX.EURMinor, FxUnitsPerEur: p.Quote.FX.UnitsText(),
		FxSource: p.Quote.FX.Source, FxReferenceDate: p.Quote.FX.ReferenceDate,
	})
	if err != nil {
		return "", "", fmt.Errorf("failed to insert crypto wallet: %w", err)
	}
	if err = queries.EnsureCryptoNativeBalanceCheck(ctx, purserdb.EnsureCryptoNativeBalanceCheckParams{
		Network: p.Network, Address: address, WalletID: walletID,
	}); err != nil {
		return "", "", fmt.Errorf("failed to register deposit address for balance checks: %w", err)
	}
	if p.Asset == "ETH" || p.Asset == "USDC" {
		if err = queries.RegisterDirectDepositCustodyAddress(ctx, purserdb.RegisterDirectDepositCustodyAddressParams{
			TenantID: p.TenantID, WalletID: walletID, Network: p.Network, Asset: p.Asset,
			Address: address, DerivationIndex: int32(derivationIndex), DerivationXpub: xpub,
		}); err != nil {
			return "", "", fmt.Errorf("failed to register crypto custody address: %w", err)
		}
	}

	hw.logger.WithFields(logging.Fields{
		"wallet_id":        walletID,
		"tenant_id":        p.TenantID,
		"purpose":          p.Purpose,
		"asset":            p.Asset,
		"network":          p.Network,
		"address":          address,
		"derivation_index": derivationIndex,
	}).Info("Generated deposit address")

	return walletID, address, nil
}

// InitializeHDWallet sets up the HD wallet state with an xpub.
// The xpub should be derived offline at BIP44 path m/44'/60'/0'/0 for Ethereum.
func (hw *HDWallet) InitializeHDWallet(ctx context.Context, xpub string, network string) error {
	testAddr, err := validateHDWalletXpub(xpub, network)
	if err != nil {
		return err
	}

	err = purserdb.New(hw.db).UpsertHDWalletState(ctx, purserdb.UpsertHDWalletStateParams{Xpub: xpub, Network: network})
	if err != nil {
		return fmt.Errorf("failed to initialize hd_wallet_state: %w", err)
	}

	hw.logger.WithFields(logging.Fields{
		"network":      network,
		"test_address": testAddr,
	}).Info("HD wallet initialized")

	return nil
}

func validateHDWalletXpub(xpub, network string) (string, error) {
	extKey, err := hdkeychain.NewKeyFromString(xpub)
	if err != nil {
		return "", fmt.Errorf("invalid xpub: %w", err)
	}
	if extKey.IsPrivate() {
		return "", fmt.Errorf("CRITICAL: received xprv instead of xpub - never store private keys")
	}

	// Validate network
	var expectedNet *chaincfg.Params
	switch network {
	case "mainnet":
		expectedNet = &chaincfg.MainNetParams
	case "testnet":
		expectedNet = &chaincfg.TestNet3Params
	default:
		return "", fmt.Errorf("invalid network: %s", network)
	}

	if !extKey.IsForNet(expectedNet) {
		return "", fmt.Errorf("xpub network mismatch")
	}

	// Test derivation
	testAddr, err := DeriveAddressFromXpub(xpub, 0)
	if err != nil {
		return "", fmt.Errorf("failed to derive test address: %w", err)
	}
	return testAddr, nil
}

// RotateHDWallet changes only the active public derivation key. Existing
// addresses retain their own derivation_xpub, and next_index never moves
// backwards, so historical funds remain sweepable with the retired xprv.
func (hw *HDWallet) RotateHDWallet(ctx context.Context, xpub, network string) (previous string, nextIndex uint32, changed bool, err error) {
	if _, err = validateHDWalletXpub(xpub, network); err != nil {
		return "", 0, false, err
	}
	err = database.WithRetryablePostgresTx(ctx, hw.db, nil, func(tx *sql.Tx) error {
		previous, nextIndex, changed = "", 0, false
		queries := purserdb.New(tx)
		state, stateErr := queries.LockHDWalletState(ctx)
		if errors.Is(stateErr, sql.ErrNoRows) {
			if initErr := queries.InitializeRotatedHDWalletState(ctx, purserdb.InitializeRotatedHDWalletStateParams{Xpub: xpub, Network: network}); initErr != nil {
				return fmt.Errorf("initialize HD wallet during rotation: %w", initErr)
			}
			changed = true
			return nil
		}
		if stateErr != nil {
			return fmt.Errorf("load active HD wallet key: %w", stateErr)
		}
		previous, nextIndex = state.Xpub, uint32(state.NextIndex)
		if strings.TrimSpace(previous) == strings.TrimSpace(xpub) {
			return errTxReadOnlyExit
		}
		if rotateErr := queries.RotateHDWalletState(ctx, purserdb.RotateHDWalletStateParams{Xpub: xpub, Network: network}); rotateErr != nil {
			return fmt.Errorf("rotate active HD wallet key: %w", rotateErr)
		}
		changed = true
		return nil
	})
	if errors.Is(err, errTxReadOnlyExit) {
		return previous, nextIndex, false, nil
	}
	if err != nil {
		return "", 0, false, err
	}
	return previous, nextIndex, changed, nil
}

// ValidateXpub checks if stored xpub can derive addresses
func (hw *HDWallet) ValidateXpub(ctx context.Context) error {
	xpub, err := purserdb.New(hw.db).GetHDWalletXpub(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("hd_wallet_state not initialized")
	}
	if err != nil {
		return err
	}

	extKey, err := hdkeychain.NewKeyFromString(xpub)
	if err != nil {
		return fmt.Errorf("invalid xpub: %w", err)
	}
	if extKey.IsPrivate() {
		return fmt.Errorf("CRITICAL: stored key is xprv not xpub")
	}

	_, err = DeriveAddressFromXpub(xpub, 0)
	return err
}
