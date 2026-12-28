package handlers

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"frameworks/api_billing/internal/appconfig"
	"frameworks/api_billing/internal/database/purserdb"
	"frameworks/api_billing/internal/fx"
	"frameworks/api_billing/internal/operator"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/billing"
	decklogclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/decklog"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/geoip"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"

	"github.com/shopspring/decimal"

	"github.com/google/uuid"
)

// CryptoMonitor manages cryptocurrency payment monitoring for both
// invoice payments and prepaid top-ups. Supports ETH, Base, and Arbitrum networks.
type CryptoMonitor struct {
	convergeFundedAccount func(context.Context, string) error
	db                    *sql.DB
	logger                logging.Logger
	decklogClient         *decklogclient.BatchedClient
	priceFeed             *PriceFeed
	stopCh                chan struct{}
	includeTestnets       bool
	rpc                   *RPCClient
	metrics               *PurserMetrics
	taxInvoices           *X402Handler
	// mu guards the fields below, which every network's scan loop uses.
	mu sync.Mutex
	// scanState is the last logged scanner inactive reason ("" = active);
	// nil until the first tick.
	scanState *string
	// networkFailures holds each failing network's last logged stage/reason.
	networkFailures map[string]string
	// nativeBalanceFailures holds each network's last logged native balance
	// check failure reason.
	nativeBalanceFailures map[string]string
	// caughtUpStamped holds the networks whose caught-up gauge this process
	// has stamped at least once.
	caughtUpStamped map[string]bool
	// verifiedChainEndpoints holds, by chainEndpointKey, the RPC endpoints
	// whose eth_chainId matched their network.
	verifiedChainEndpoints map[string]bool
	// chainMismatchLogged holds, by chainEndpointKey, the endpoints whose
	// chain id mismatch has been logged since they last matched.
	chainMismatchLogged map[string]bool
}

// CryptoTransaction represents a blockchain transaction
type CryptoTransaction struct {
	EventID       string    `json:"-"`
	Hash          string    `json:"hash"`
	From          string    `json:"from"`
	To            string    `json:"to"`
	Value         string    `json:"value"`
	Confirmations int       `json:"confirmations"`
	BlockNumber   int64     `json:"block_number"`
	BlockTime     time.Time `json:"block_time"`
}

// PendingWallet represents an active crypto wallet awaiting payment
type PendingWallet struct {
	TaxProfile          CryptoBillingProfile
	TaxDocumentKind     string
	ID                  string
	TenantID            string
	Purpose             string  // 'invoice' or 'prepaid'
	InvoiceID           *string // set for invoice purpose
	ExpectedAmountCents *int64  // set for prepaid purpose
	Asset               string  // ETH, USDC, LPT
	Network             string  // ethereum, base, arbitrum, base-sepolia, arbitrum-sepolia
	WalletAddress       string
	InvoiceAmount       *float64 // invoice amount in currency (for invoice purpose)
	InvoiceCurrency     *string  // invoice currency (for invoice purpose)

	// Locked quote — see DepositQuote. FX is nil for a wallet written before
	// FX fields existed.
	ExpectedAmountBaseUnits *big.Int
	QuotedPriceUSD          decimal.Decimal
	FX                      *fx.Record
	QuoteSource             string
	CreditedAmountCurrency  string
	ClientIP                string

	// Detected-but-not-yet-confirmed state.
	Status    string // 'pending' or 'confirming'
	TxHash    string // populated once a matching tx has been seen
	ExpiresAt time.Time
}

// NewCryptoMonitorWithMetrics creates a crypto payment monitor. geoipReader
// resolves the payer country on the tax invoices it issues and may be nil.
func NewCryptoMonitorWithMetrics(database *sql.DB, log logging.Logger, decklogSvc *decklogclient.BatchedClient, metrics *PurserMetrics, geoipReader *geoip.Reader) *CryptoMonitor {
	rpc := NewRPCClient()
	return &CryptoMonitor{
		db:              database,
		logger:          log,
		decklogClient:   decklogSvc,
		priceFeed:       NewPriceFeed(rpc, log),
		stopCh:          make(chan struct{}),
		includeTestnets: appconfig.Runtime().X402IncludeTestnets,
		rpc:             rpc,
		metrics:         metrics,
		taxInvoices:     NewX402Handler(database, log, NewHDWallet(database, log), rpc, nil, geoipReader),
	}
}

// Start begins monitoring crypto payments
func (cm *CryptoMonitor) Start(ctx context.Context) {
	networks := DepositNetworks(cm.includeTestnets)
	cm.logger.WithFields(logging.Fields{
		"network_count":    len(networks),
		"include_testnets": cm.includeTestnets,
	}).Info("Starting crypto payment monitor (multi-chain)")
	cm.warnSingleRPCEndpoints(networks)

	var loops sync.WaitGroup
	for _, network := range networks {
		loops.Go(func() {
			cm.every(ctx, cryptoMonitorInterval, func() { cm.scanNetworkDeposits(ctx, network) })
		})
	}
	cm.every(ctx, cryptoMonitorInterval, func() { cm.reconcileCryptoAccounting(ctx) })
	loops.Wait()
	cm.logger.Info("Crypto monitor stopped")
}

const cryptoMonitorInterval = 10 * time.Second

// every runs tick at once and then on each interval until the monitor stops.
func (cm *CryptoMonitor) every(ctx context.Context, interval time.Duration, tick func()) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		tick()
		select {
		case <-ctx.Done():
			return
		case <-cm.stopCh:
			return
		case <-ticker.C:
		}
	}
}

// Stop stops the crypto payment monitor
func (cm *CryptoMonitor) Stop() {
	close(cm.stopCh)
}

// checkPendingPayments checks all active crypto wallets for payments.
// Handles both invoice payments and prepaid top-ups across all supported networks.
func (cm *CryptoMonitor) checkPendingPayments(ctx context.Context) {
	// Query all unsettled wallets - both invoice and prepaid. Quote expiry ends
	// the promised conversion, not our custody responsibility: an address
	// remains observable so late funds cannot silently disappear.
	// For invoice: join with billing_invoices to get expected amount
	// For prepaid: use expected_amount_cents directly
	rows, err := purserdb.New(cm.db).ListPendingCryptoWallets(ctx)

	if err != nil {
		cm.logger.WithFields(logging.Fields{
			"error": err,
		}).Error("Failed to fetch active crypto wallets")
		return
	}
	for _, row := range rows {
		wallet := PendingWallet{
			ID: row.ID, TenantID: row.TenantID, Purpose: row.Purpose,
			Asset: row.Asset, Network: row.Network, WalletAddress: row.WalletAddress,
			Status: row.Status, TxHash: row.TxHash, ExpiresAt: row.ExpiresAt,
			QuoteSource: row.QuoteSource, CreditedAmountCurrency: row.CreditedAmountCurrency, ClientIP: row.ClientIp,
		}
		if row.InvoiceID != "" {
			wallet.InvoiceID = &row.InvoiceID
		}
		if row.ExpectedAmountCents.Valid {
			wallet.ExpectedAmountCents = &row.ExpectedAmountCents.Int64
		}
		if row.InvoiceCurrency != "" {
			wallet.InvoiceAmount = &row.InvoiceAmount
			wallet.InvoiceCurrency = &row.InvoiceCurrency
		}
		if row.ExpectedAmountBaseUnits != "" {
			wallet.ExpectedAmountBaseUnits, _ = new(big.Int).SetString(row.ExpectedAmountBaseUnits, 10)
		}
		if row.QuotedPriceUsd != "" {
			if d, decErr := decimal.NewFromString(row.QuotedPriceUsd); decErr == nil {
				wallet.QuotedPriceUSD = d
			}
		}
		record, recordErr := storedFXRecord(row.OriginalAmountCents, row.OriginalCurrency, row.EurAmountCents, row.FxUnitsPerEur, row.FxSource, row.FxReferenceDate)
		if recordErr != nil {
			cm.logger.WithError(recordErr).WithField("wallet_id", row.ID).Error("Crypto wallet has unreadable FX fields")
			continue
		}
		wallet.FX = record
		if len(row.TaxProfileSnapshot) > 0 {
			if err := json.Unmarshal(row.TaxProfileSnapshot, &wallet.TaxProfile); err != nil {
				cm.logger.WithError(err).Error("Invalid retained crypto tax snapshot")
				continue
			}
		}
		wallet.TaxDocumentKind = row.TaxDocumentKind
		cm.checkWalletForPayments(ctx, wallet)
	}
}

// checkWalletForPayments checks a specific wallet address for payments
func (cm *CryptoMonitor) checkWalletForPayments(ctx context.Context, wallet PendingWallet) {
	// Get network config
	network, ok := Networks[wallet.Network]
	if !ok {
		cm.logger.WithFields(logging.Fields{
			"wallet_id": wallet.ID,
			"network":   wallet.Network,
		}).Error("Unknown network for wallet")
		return
	}

	// Check if network is enabled (testnets only if configured)
	if network.IsTestnet && !cm.includeTestnets {
		return // Skip testnet wallets when testnets disabled
	}

	// Compute the on-chain amount we expect to see in the asset's whole-token
	// units. New invoice and prepaid wallets persist expected_amount_base_units;
	// rows without a quote are ignored so they cannot settle against stale
	// currency assumptions.
	var expectedAmount float64
	switch {
	case wallet.ExpectedAmountBaseUnits != nil:
		td, ok := TokenDecimals(wallet.Asset)
		if !ok {
			cm.logger.WithFields(logging.Fields{"wallet_id": wallet.ID, "asset": wallet.Asset}).Error("Unknown token decimals")
			return
		}
		expectedAmount, _ = decimal.NewFromBigInt(wallet.ExpectedAmountBaseUnits, -td).Float64()
	default:
		cm.logger.WithFields(logging.Fields{
			"wallet_id": wallet.ID,
			"purpose":   wallet.Purpose,
		}).Error("Missing expected amount for wallet")
		return
	}

	if wallet.Purpose == "prepaid" && wallet.Asset == "LPT" {
		// LPT prepaid stays gated until a non-Chainlink price source is wired
		// (no LPT/USD aggregator exists). Skip silently to avoid log spam.
		return
	}

	cm.logger.WithFields(logging.Fields{
		"wallet_id":       wallet.ID,
		"purpose":         wallet.Purpose,
		"asset":           wallet.Asset,
		"network":         wallet.Network,
		"address":         wallet.WalletAddress,
		"expected_amount": expectedAmount,
	}).Debug("Checking wallet for payments")

	var transactions []CryptoTransaction
	var err error

	// Fetch transactions based on asset type and network
	switch wallet.Asset {
	case "ETH":
		transactions, err = cm.getETHTransactions(ctx, network, wallet.WalletAddress)
	case "USDC":
		transactions, err = cm.getUSDCTransactionsForNetwork(ctx, network, wallet.WalletAddress)
	case "LPT":
		// LPT only exists on Ethereum mainnet
		if network.LPTContract == "" {
			cm.logger.WithFields(logging.Fields{
				"network": wallet.Network,
				"asset":   wallet.Asset,
			}).Debug("LPT not available on this network")
			return
		}
		transactions, err = cm.getERC20TransactionsForNetwork(ctx, network, wallet.WalletAddress, network.LPTContract)
	default:
		cm.logger.WithFields(logging.Fields{
			"asset": wallet.Asset,
		}).Error("Unsupported crypto asset")
		return
	}

	if err != nil {
		cm.logger.WithFields(logging.Fields{
			"error":   err,
			"asset":   wallet.Asset,
			"network": wallet.Network,
			"address": wallet.WalletAddress,
		}).Error("Failed to fetch transactions")
		return
	}

	// Walk the transactions newest-first; first match wins.
	//
	// Three states per match:
	//   - amountSeen=true, confirmed=true  → credit the wallet now
	//   - amountSeen=true, confirmed=false → record `confirming` state so the
	//     UI/agent can show "detected, waiting for N confirmations"
	//   - amountSeen=false                 → keep looking
	for _, tx := range transactions {
		match := cm.evaluatePayment(tx, wallet, expectedAmount, network)
		if !match.amountSeen {
			continue
		}
		if match.confirmed {
			if wallet.Purpose == "invoice" && wallet.ExpectedAmountBaseUnits != nil && match.txBaseUnits.Cmp(wallet.ExpectedAmountBaseUnits) < 0 {
				reason := "invoice payment is below the exact quote"
				cm.markDepositForReview(wallet, tx, match.txBaseUnits, reason)
				return
			}
			// The locked quote no longer prices a receipt after expiry, and a
			// live re-price would change the credited amount after the fact.
			if time.Now().After(wallet.ExpiresAt) {
				cm.markDepositForReview(wallet, tx, match.txBaseUnits, cryptoQuoteExpiredReviewReason)
				return
			}
			cm.confirmPayment(wallet, tx, match.txBaseUnits, match.txAmount)
		} else {
			cm.markConfirming(wallet, tx)
		}
		return
	}
}

// cryptoQuoteExpiredReviewReason marks a receipt that arrived after its
// deposit quote expired; it is retained for operator review without credit.
const cryptoQuoteExpiredReviewReason = "quote_expired"

// cryptoSharedTransactionReviewReason marks a deposit event whose transaction
// already completed another deposit wallet. A wallet records one transaction
// hash per network, so a transaction paying two deposit addresses can settle
// only the first automatically.
const cryptoSharedTransactionReviewReason = "transaction_already_recorded_on_another_wallet"

func (cm *CryptoMonitor) markDepositForReview(wallet PendingWallet, tx CryptoTransaction, baseUnits *big.Int, reason string) {
	if baseUnits == nil {
		return
	}
	rows, err := purserdb.New(cm.db).MarkCryptoWalletForReview(context.Background(), purserdb.MarkCryptoWalletForReviewParams{
		TxHash:                  sql.NullString{String: tx.Hash, Valid: tx.Hash != ""},
		ReceivedAmountBaseUnits: baseUnits.String(),
		BlockNumber:             sql.NullInt64{Int64: tx.BlockNumber, Valid: true},
		Confirmations:           int32(tx.Confirmations),
		WalletID:                wallet.ID,
		TenantID:                wallet.TenantID,
	})
	if err != nil {
		cm.logger.WithError(err).WithField("wallet_id", wallet.ID).Error("Failed to retain crypto deposit for review")
		return
	}
	if rows != 1 {
		cm.logger.WithFields(logging.Fields{"wallet_id": wallet.ID, "tenant_id": wallet.TenantID}).Error("Crypto review update matched no tenant-scoped row")
		return
	}
	cm.logger.WithFields(logging.Fields{
		"wallet_id": wallet.ID,
		"tenant_id": wallet.TenantID,
		"tx_hash":   tx.Hash,
		"reason":    reason,
	}).Warn("Crypto deposit requires operator review")
}

// paymentMatch carries everything the caller needs to act on a tx without
// re-parsing the same value.
type paymentMatch struct {
	amountSeen  bool     // tx amount within tolerance of the wallet's expected amount
	confirmed   bool     // also has the network's required confirmation count
	txBaseUnits *big.Int // exact on-chain amount in token base units
	txAmount    float64  // whole-token display value persisted on invoice payment rows
}

// evaluatePayment checks whether `tx` is a valid receipt for `wallet` and
// returns whether it's also confirmed enough to credit. Money math operates
// on `*big.Int` base units to avoid 18-decimal float truncation; the float
// `txAmount` is only a display/audit value persisted on invoice payment rows.
func (cm *CryptoMonitor) evaluatePayment(tx CryptoTransaction, wallet PendingWallet, expectedAmount float64, network NetworkConfig) paymentMatch {
	baseUnits, err := parseTransactionBaseUnits(tx.Value)
	if err != nil {
		cm.logger.WithFields(logging.Fields{
			"error":    err,
			"tx_value": tx.Value,
			"asset":    wallet.Asset,
		}).Error("Failed to parse transaction base units")
		return paymentMatch{}
	}

	td, ok := TokenDecimals(wallet.Asset)
	if !ok {
		cm.logger.WithFields(logging.Fields{"asset": wallet.Asset}).Error("Unknown token decimals")
		return paymentMatch{}
	}

	// txAmount: whole-token float; lossy at the 18-decimal end but only used
	// for invoice-path display, never for credit math.
	txAmountFloat, _ := decimal.NewFromBigInt(baseUnits, -td).Float64()

	amountSeen := false
	switch {
	case wallet.ExpectedAmountBaseUnits != nil && wallet.Purpose == "invoice":
		// Every positive invoice deposit is observed. Only an exact quote match
		// can settle automatically; partial and excess payments are retained for
		// explicit allocation instead of silently marking the invoice paid.
		amountSeen = baseUnits.Sign() > 0
	case wallet.ExpectedAmountBaseUnits != nil:
		// Prepaid quotes require at least the requested amount, then credit the
		// actual confirmed receipt so an overpayment is never discarded.
		amountSeen = baseUnits.Cmp(wallet.ExpectedAmountBaseUnits) >= 0
	default:
		amountSeen = txAmountFloat >= expectedAmount*0.999
	}

	confirmed := tx.Confirmations >= network.Confirmations
	return paymentMatch{
		amountSeen:  amountSeen,
		confirmed:   confirmed,
		txBaseUnits: baseUnits,
		txAmount:    txAmountFloat,
	}
}

// markConfirming preserves explorer-compatibility observations that have not
// reached their network confirmation threshold. The JSON-RPC scanner records
// only finalized events, but the compatibility monitor still calls this path.
//
//nolint:unused // Used by the explorer compatibility monitor.
func (cm *CryptoMonitor) markConfirming(wallet PendingWallet, tx CryptoTransaction) {
	ctx := context.Background()
	if tx.Hash != "" {
		exists, err := purserdb.New(cm.db).CryptoWalletTransactionExists(ctx, purserdb.CryptoWalletTransactionExistsParams{
			Network: wallet.Network, TxHash: sql.NullString{String: tx.Hash, Valid: true}, WalletID: wallet.ID,
		})
		if err != nil {
			cm.logger.WithFields(logging.Fields{"error": err}).Error("Failed to check tx dedup in markConfirming")
			return
		}
		if exists {
			return
		}
	}

	now := time.Now()
	rowsAffected, err := purserdb.New(cm.db).MarkCryptoWalletConfirming(ctx, purserdb.MarkCryptoWalletConfirmingParams{
		TxHash: sql.NullString{String: tx.Hash, Valid: tx.Hash != ""}, Confirmations: int32(tx.Confirmations),
		DetectedAt: sql.NullTime{Time: now, Valid: true}, WalletID: wallet.ID, TenantID: wallet.TenantID,
	})
	if err != nil {
		cm.logger.WithFields(logging.Fields{"error": err, "wallet_id": wallet.ID, "tx_hash": tx.Hash}).Error("Failed to mark wallet confirming")
		return
	}
	if rowsAffected == 0 {
		cm.logger.WithFields(logging.Fields{"error": err, "wallet_id": wallet.ID, "tenant_id": wallet.TenantID}).Warn("Wallet confirming update did not converge")
		return
	}
	cm.logger.WithFields(logging.Fields{"wallet_id": wallet.ID, "tx_hash": tx.Hash, "confirmations": tx.Confirmations}).Debug("Wallet marked confirming")
}

// errCryptoConfirmationAbandoned rolls back a payment confirmation whose
// guarded update found the wallet or deposit event already claimed.
var errCryptoConfirmationAbandoned = errors.New("crypto payment confirmation abandoned")

// confirmPayment processes a confirmed crypto payment.
// Invoice and prepaid wallets both validate the on-chain receipt against the
// locked base-unit quote persisted when the address was created; prepaid
// wallets then credit the tenant balance using the same locked quote.
func (cm *CryptoMonitor) confirmPayment(wallet PendingWallet, tx CryptoTransaction, txBaseUnits *big.Int, txAmount float64) {
	ctx := context.Background()
	if tx.Hash != "" {
		exists, err := purserdb.New(cm.db).CryptoWalletTransactionExists(ctx, purserdb.CryptoWalletTransactionExistsParams{
			Network: wallet.Network, TxHash: sql.NullString{String: tx.Hash, Valid: true}, WalletID: wallet.ID,
		})
		if err != nil {
			cm.logger.WithFields(logging.Fields{"error": err}).Error("Failed to check crypto transaction deduplication")
			return
		}
		if exists {
			cm.logger.WithFields(logging.Fields{
				"wallet_id": wallet.ID,
				"event_id":  tx.EventID,
				"tx_hash":   tx.Hash,
			}).Warn("Duplicate crypto transaction detected")
			if tx.EventID != "" {
				// A confirmed event would be offered for allocation again every
				// tick; review_required leaves it for an operator to settle.
				if err := purserdb.New(cm.db).MarkCryptoDepositAllocationReview(ctx, purserdb.MarkCryptoDepositAllocationReviewParams{
					WalletID: wallet.ID, AllocationError: sql.NullString{String: cryptoSharedTransactionReviewReason, Valid: true}, EventID: tx.EventID,
				}); err != nil {
					cm.logger.WithError(err).WithField("event_id", tx.EventID).Error("Failed to retain shared-transaction crypto deposit for review")
				}
			}
			return
		}
	}

	cm.logger.WithFields(logging.Fields{
		"wallet_id":     wallet.ID,
		"purpose":       wallet.Purpose,
		"tx_hash":       tx.Hash,
		"confirmations": tx.Confirmations,
	}).Info("Confirming crypto payment")

	now := time.Now()

	var creditedCents int64
	var creditedCurrency string
	var overpaymentCents int64
	var overpaymentCurrency string
	var invoicePayment *confirmedInvoicePayment

	// logFailure reports the step that ended the last attempt. A begin failure
	// never enters the closure; a commit failure follows a completed body.
	logFailure := func(err error) {
		cm.logger.WithFields(logging.Fields{"error": err}).Error("Failed to begin transaction")
	}
	err := database.WithRetryablePostgresTx(ctx, cm.db, nil, func(dbTx *sql.Tx) error {
		creditedCents, creditedCurrency = 0, ""
		overpaymentCents, overpaymentCurrency = 0, ""
		invoicePayment = nil

		var err error
		switch wallet.Purpose {
		case "invoice":
			invoicePayment, err = cm.confirmInvoicePayment(ctx, dbTx, wallet, tx, txAmount, now)
			if err == nil {
				overpaymentCents, overpaymentCurrency, err = cm.creditInvoiceOverpaymentTx(ctx, dbTx, wallet, txBaseUnits, now)
			}
		case "prepaid":
			creditedCents, creditedCurrency, err = cm.confirmPrepaidTopup(ctx, dbTx, wallet, tx, txBaseUnits, now)
		default:
			err = fmt.Errorf("unknown wallet purpose: %s", wallet.Purpose)
		}

		if err != nil {
			logFailure = func(err error) {
				cm.logger.WithFields(logging.Fields{
					"error":     err,
					"wallet_id": wallet.ID,
					"purpose":   wallet.Purpose,
				}).Error("Failed to confirm payment")
			}
			return err
		}

		// Persist the exact on-chain receipt in base units; no float round-trip.
		queries := purserdb.New(dbTx)
		rowsAffected, err := queries.CompleteCryptoWallet(ctx, purserdb.CompleteCryptoWalletParams{
			TxHash: sql.NullString{String: tx.Hash, Valid: tx.Hash != ""}, ReceivedAmountBaseUnits: txBaseUnits.String(),
			BlockNumber: sql.NullInt64{Int64: tx.BlockNumber, Valid: true}, Confirmations: int32(tx.Confirmations),
			CompletedAt: sql.NullTime{Time: now, Valid: true}, WalletID: wallet.ID, TenantID: wallet.TenantID,
		})
		if err != nil {
			logFailure = func(err error) {
				cm.logger.WithFields(logging.Fields{"error": err}).Error("Failed to update wallet status")
			}
			return err
		}
		if rowsAffected == 0 {
			logFailure = func(error) {
				cm.logger.WithFields(logging.Fields{
					"wallet_id": wallet.ID,
					"tenant_id": wallet.TenantID,
				}).Error("Wallet completion update matched no tenant-scoped row")
			}
			return errCryptoConfirmationAbandoned
		}
		if tx.EventID != "" {
			eventRows, eventErr := queries.AllocateCryptoDepositEvent(ctx, purserdb.AllocateCryptoDepositEventParams{
				WalletID: wallet.ID, EventID: tx.EventID,
			})
			if eventErr != nil {
				logFailure = func(err error) {
					cm.logger.WithError(err).WithField("event_id", tx.EventID).Error("Failed to allocate crypto deposit event")
				}
				return eventErr
			}
			if eventRows != 1 {
				logFailure = func(error) {
					cm.logger.WithField("event_id", tx.EventID).Error("Crypto deposit event was already allocated")
				}
				return errCryptoConfirmationAbandoned
			}
		}
		if err = enqueueCryptoPaymentEventsTx(ctx, dbTx, wallet, tx, invoicePayment, creditedCents, creditedCurrency, overpaymentCents, overpaymentCurrency); err != nil {
			logFailure = func(err error) {
				cm.logger.WithError(err).WithField("wallet_id", wallet.ID).Error("Failed to enqueue crypto payment billing events")
			}
			return err
		}
		logFailure = func(err error) {
			cm.logger.WithFields(logging.Fields{"error": err}).Error("Failed to commit payment confirmation")
		}
		return nil
	})
	if err != nil {
		logFailure(err)
		return
	}
	if (creditedCents > 0 || overpaymentCents > 0) && cm.convergeFundedAccount != nil {
		if convergeErr := cm.convergeFundedAccount(ctx, wallet.TenantID); convergeErr != nil {
			cm.logger.WithError(convergeErr).WithField("tenant_id", wallet.TenantID).Warn("Crypto funded account activation pending")
		}
	}
	if wallet.Purpose == "prepaid" && cm.taxInvoices != nil {
		if _, invoiceErr := cm.taxInvoices.generateCryptoTopupInvoice(
			ctx, wallet.TenantID, creditedCents, "crypto_payment", tx.Hash, wallet.ClientIP, wallet.Network,
		); invoiceErr != nil {
			recordCryptoAccountingAnomaly(ctx, cm.db, cm.logger, wallet.TenantID,
				"tax_document_missing", wallet.Network, "crypto_payment", tx.Hash,
				creditedCents, invoiceErr.Error(), map[string]any{"wallet_id": wallet.ID})
			cm.logger.WithError(invoiceErr).WithField("wallet_id", wallet.ID).Error("Failed to ensure direct crypto top-up tax document")
		} else {
			resolveCryptoAccountingAnomaly(ctx, cm.db, cm.logger,
				"tax_document_missing", "crypto_payment", tx.Hash, "tax document created")
		}
	}

	fields := logging.Fields{
		"wallet_id": wallet.ID,
		"tenant_id": wallet.TenantID,
		"purpose":   wallet.Purpose,
		"tx_hash":   tx.Hash,
	}
	if wallet.Purpose == "prepaid" {
		fields["credited_cents"] = creditedCents
		fields["credited_currency"] = creditedCurrency
		fields["asset"] = wallet.Asset
	}
	cm.logger.WithFields(fields).Info("Crypto payment confirmed successfully")
}

// enqueueCryptoPaymentEventsTx writes the billing events for a confirmed
// crypto wallet through the confirmation transaction, so the ledger credit,
// wallet completion, and their events commit together.
func enqueueCryptoPaymentEventsTx(ctx context.Context, dbTx *sql.Tx, wallet PendingWallet, tx CryptoTransaction, invoicePayment *confirmedInvoicePayment, creditedCents int64, creditedCurrency string, overpaymentCents int64, overpaymentCurrency string) error {
	switch {
	case wallet.Purpose == "invoice" && wallet.InvoiceID != nil:
		if invoicePayment == nil {
			return nil
		}
		if err := emitBillingEventTx(ctx, dbTx, eventPaymentSucceeded, wallet.TenantID, "payment", invoicePayment.PaymentID, &ipcpb.BillingEvent{
			PaymentId: invoicePayment.PaymentID,
			InvoiceId: *wallet.InvoiceID,
			Amount:    invoicePayment.Amount,
			Currency:  invoicePayment.Currency,
			Provider:  "crypto",
			Status:    "confirmed",
			Asset:     wallet.Asset,
			TxHash:    tx.Hash,
			Network:   wallet.Network,
		}); err != nil {
			return err
		}
		if err := enqueueInvoicePaidTx(ctx, dbTx, *wallet.InvoiceID, &legacyBillingEvent{
			eventType: eventInvoicePaid, resourceType: "invoice", resourceID: *wallet.InvoiceID,
			payload: &ipcpb.BillingEvent{
				InvoiceId: *wallet.InvoiceID,
				Amount:    invoicePayment.Amount,
				Currency:  invoicePayment.Currency,
				Provider:  "crypto",
				Status:    "paid",
				Asset:     wallet.Asset,
				TxHash:    tx.Hash,
				Network:   wallet.Network,
			},
		}); err != nil {
			return err
		}
		if overpaymentCents > 0 {
			credited, err := topupCreditedEvent(wallet.TenantID, wallet.ID, overpaymentCents, overpaymentCurrency)
			if err != nil {
				return err
			}
			return emitBillingEventsTx(ctx, dbTx, eventTopupCredited, wallet.TenantID, "topup", wallet.ID, &ipcpb.BillingEvent{
				TopupId: wallet.ID, Amount: float64(overpaymentCents) / 100,
				Currency: overpaymentCurrency, Provider: "crypto_overpayment",
				Status: "credited", Asset: wallet.Asset, TxHash: tx.Hash, Network: wallet.Network,
			}, credited)
		}
		return nil
	case wallet.Purpose == "prepaid":
		credited, err := topupCreditedEvent(wallet.TenantID, wallet.ID, creditedCents, creditedCurrency)
		if err != nil {
			return err
		}
		return emitBillingEventsTx(ctx, dbTx, eventTopupCredited, wallet.TenantID, "topup", wallet.ID, &ipcpb.BillingEvent{
			TopupId:  wallet.ID,
			Amount:   float64(creditedCents) / 100.0,
			Currency: creditedCurrency,
			Provider: "crypto",
			Status:   "credited",
			Asset:    wallet.Asset,
			TxHash:   tx.Hash,
			Network:  wallet.Network,
		}, credited)
	default:
		return nil
	}
}

func (cm *CryptoMonitor) reconcileCompletedCryptoTopupInvoices(ctx context.Context) {
	if cm.taxInvoices == nil {
		return
	}
	rows, err := purserdb.New(cm.db).ListCompletedCryptoTopupsMissingInvoice(ctx)
	if err != nil {
		cm.logger.WithError(err).Warn("Failed to load direct crypto top-ups missing tax documents")
		return
	}
	for _, row := range rows {
		if !row.CreditedAmountCents.Valid || !row.CreditedAmountCurrency.Valid || !row.TxHash.Valid {
			cm.logger.WithField("tenant_id", row.TenantID).Warn("Direct crypto top-up invoice candidate is missing required settlement data")
			continue
		}
		if !strings.EqualFold(row.CreditedAmountCurrency.String, billing.LedgerCurrency) {
			recordCryptoAccountingAnomaly(ctx, cm.db, cm.logger, row.TenantID,
				"tax_document_missing", row.Network, "crypto_payment", row.TxHash.String,
				row.CreditedAmountCents.Int64, fmt.Sprintf("credited currency %q is not the ledger currency", row.CreditedAmountCurrency.String), map[string]any{})
			continue
		}
		amountEurCents := row.CreditedAmountCents.Int64
		if _, invoiceErr := cm.taxInvoices.generateCryptoTopupInvoice(ctx, row.TenantID, amountEurCents, "crypto_payment", row.TxHash.String, row.ClientIp, row.Network); invoiceErr != nil {
			recordCryptoAccountingAnomaly(ctx, cm.db, cm.logger, row.TenantID,
				"tax_document_missing", row.Network, "crypto_payment", row.TxHash.String,
				amountEurCents, invoiceErr.Error(), map[string]any{})
			cm.logger.WithError(invoiceErr).WithField("tx_hash", row.TxHash.String).Warn("Failed to reconcile direct crypto top-up tax document")
		} else {
			resolveCryptoAccountingAnomaly(ctx, cm.db, cm.logger,
				"tax_document_missing", "crypto_payment", row.TxHash.String, "tax document created")
		}
	}
}

// quotedEURCents values a receipt at the wallet's locked quote: the quoted EUR
// amount scaled by the receipt's share of the quoted base units.
func quotedEURCents(wallet PendingWallet, baseUnits *big.Int) (int64, error) {
	if baseUnits == nil || baseUnits.Sign() <= 0 {
		return 0, nil
	}
	if wallet.FX == nil {
		return 0, fmt.Errorf("wallet %s has no FX fields", wallet.ID)
	}
	if wallet.ExpectedAmountBaseUnits == nil || wallet.ExpectedAmountBaseUnits.Sign() <= 0 {
		return 0, fmt.Errorf("wallet %s has no quoted base units", wallet.ID)
	}
	scaled, err := wallet.FX.Scale(baseUnits, wallet.ExpectedAmountBaseUnits)
	if err != nil {
		return 0, err
	}
	return scaled.EURMinor, nil
}

func (cm *CryptoMonitor) creditInvoiceOverpaymentTx(ctx context.Context, tx *sql.Tx, wallet PendingWallet, received *big.Int, now time.Time) (int64, string, error) {
	if wallet.ExpectedAmountBaseUnits == nil || received == nil || received.Cmp(wallet.ExpectedAmountBaseUnits) <= 0 {
		return 0, "", nil
	}
	surplus := new(big.Int).Sub(new(big.Int).Set(received), wallet.ExpectedAmountBaseUnits)
	currency := billing.LedgerCurrency
	amountCents, err := quotedEURCents(wallet, surplus)
	if err != nil {
		return 0, "", err
	}
	if amountCents <= 0 {
		return 0, "", fmt.Errorf("invoice overpayment is below the smallest creditable currency unit")
	}
	queries := purserdb.New(tx)
	standing, err := LockPrepaidStandingTx(ctx, tx, wallet.TenantID)
	if err != nil {
		return 0, "", err
	}
	if ensureErr := queries.EnsurePrepaidBalanceRow(ctx, purserdb.EnsurePrepaidBalanceRowParams{TenantID: wallet.TenantID, Currency: currency}); ensureErr != nil {
		return 0, "", ensureErr
	}
	newBalance, err := queries.AddPrepaidBalance(ctx, purserdb.AddPrepaidBalanceParams{
		AmountCents: amountCents, TenantID: wallet.TenantID, Currency: currency,
	})
	if err != nil {
		return 0, "", err
	}
	if _, err := standing.SettleTx(ctx, tx); err != nil {
		return 0, "", err
	}
	if err := queries.InsertBalanceTransaction(ctx, purserdb.InsertBalanceTransactionParams{
		ID: uuid.New(), TenantID: wallet.TenantID, AmountCents: amountCents, BalanceAfterCents: newBalance,
		TransactionType: "topup", Description: sql.NullString{String: fmt.Sprintf("Crypto invoice overpayment via %s", wallet.Asset), Valid: true},
		ReferenceID: sql.NullString{String: wallet.ID, Valid: true}, ReferenceType: sql.NullString{String: "crypto_invoice_overpayment", Valid: true},
		ActorKind: sql.NullString{String: "system", Valid: true}, Reason: sql.NullString{String: "confirmed receipt exceeded exact invoice quote", Valid: true},
		CreatedAt: sql.NullTime{Time: now, Valid: true},
	}); err != nil {
		return 0, "", err
	}
	if _, err := queries.SetCryptoWalletCreditedAmount(ctx, purserdb.SetCryptoWalletCreditedAmountParams{
		AmountCents: sql.NullInt64{Int64: amountCents, Valid: true}, Currency: sql.NullString{String: currency, Valid: true},
		WalletID: wallet.ID, TenantID: wallet.TenantID,
	}); err != nil {
		return 0, "", err
	}
	return amountCents, currency, nil
}

type confirmedInvoicePayment struct {
	PaymentID string
	Amount    float64
	Currency  string
}

// confirmInvoicePayment marks the pending invoice payment intent as confirmed.
func (cm *CryptoMonitor) confirmInvoicePayment(ctx context.Context, dbTx *sql.Tx, wallet PendingWallet, tx CryptoTransaction, txAmount float64, now time.Time) (*confirmedInvoicePayment, error) {
	if wallet.InvoiceID == nil {
		return nil, fmt.Errorf("invoice_id is nil for invoice wallet")
	}

	method := ""
	switch wallet.Asset {
	case "ETH":
		method = "crypto_eth"
	case "USDC":
		method = "crypto_usdc"
	default:
		return nil, fmt.Errorf("unsupported invoice asset: %s", wallet.Asset)
	}

	queries := purserdb.New(dbTx)
	row, err := queries.ConfirmCryptoInvoicePayment(ctx, purserdb.ConfirmCryptoInvoicePaymentParams{
		TxHash: sql.NullString{String: tx.Hash, Valid: tx.Hash != ""}, ConfirmedAt: sql.NullTime{Time: now, Valid: true},
		ActualTxAmount: sql.NullString{String: strconv.FormatFloat(txAmount, 'f', -1, 64), Valid: true},
		AssetType:      sql.NullString{String: wallet.Asset, Valid: true}, Network: sql.NullString{String: wallet.Network, Valid: true},
		BlockNumber: sql.NullInt64{Int64: tx.BlockNumber, Valid: true}, InvoiceID: *wallet.InvoiceID, TenantID: wallet.TenantID,
		Method: method, WalletAddress: sql.NullString{String: wallet.WalletAddress, Valid: wallet.WalletAddress != ""},
		SupplierSnapshot: DocumentSupplierSnapshot(),
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("pending invoice payment not found for wallet %s", wallet.ID)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to confirm payment record: %w", err)
	}

	rowsAffected, err := queries.MarkCryptoInvoicePaid(ctx, purserdb.MarkCryptoInvoicePaidParams{
		PaidAt: sql.NullTime{Time: now, Valid: true}, InvoiceID: *wallet.InvoiceID, TenantID: wallet.TenantID,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to update invoice status: %w", err)
	}
	if rowsAffected == 0 {
		return nil, fmt.Errorf("invoice %s is not payable for tenant %s", *wallet.InvoiceID, wallet.TenantID)
	}
	if err := operator.ComputeAndPersistCredits(ctx, dbTx, *wallet.InvoiceID, "paid"); err != nil {
		return nil, fmt.Errorf("persist operator credits: %w", err)
	}

	return &confirmedInvoicePayment{PaymentID: row.ID, Amount: row.Amount, Currency: row.Currency}, nil
}

// confirmPrepaidTopup credits a tenant's prepaid balance and returns the
// amount/currency actually credited so the calling event emitter doesn't
// have to recompute (and can't drift out of sync with this function's math).
//
// All money math operates on `*big.Int` base units and `decimal.Decimal`;
// no float conversions on the credit path.
func (cm *CryptoMonitor) confirmPrepaidTopup(ctx context.Context, dbTx *sql.Tx, wallet PendingWallet, tx CryptoTransaction, txBaseUnits *big.Int, now time.Time) (int64, string, error) {
	if wallet.ExpectedAmountCents == nil {
		return 0, "", fmt.Errorf("expected_amount_cents is nil for prepaid wallet")
	}
	if txBaseUnits == nil || txBaseUnits.Sign() <= 0 {
		return 0, "", fmt.Errorf("invalid tx base units")
	}

	if wallet.CreditedAmountCurrency != "" && !strings.EqualFold(wallet.CreditedAmountCurrency, billing.LedgerCurrency) {
		return 0, "", fmt.Errorf("prepaid wallet %s credits %s, not the ledger currency", wallet.ID, wallet.CreditedAmountCurrency)
	}
	currency := billing.LedgerCurrency

	// The quote fixed the EUR amount the expected receipt credits; a larger
	// receipt credits the same EUR per base unit, so an overpayment is never
	// discarded and no live price or rate is consulted.
	amountCents, err := quotedEURCents(wallet, txBaseUnits)
	if err != nil {
		return 0, "", err
	}
	var advanceCash fx.Record
	if wallet.TaxProfile.TaxAssessment != nil && wallet.TaxProfile.TaxAssessment.PolicyVersion == billing.CurrentCryptoTopupTaxPolicy {
		advanceCash, err = wallet.FX.Scale(txBaseUnits, wallet.ExpectedAmountBaseUnits)
		if err != nil {
			return 0, "", err
		}
		if advanceCash, err = resizeCryptoAdvance(&wallet.TaxProfile, advanceCash); err != nil {
			return 0, "", err
		}
		amountCents = wallet.TaxProfile.TaxAssessment.Advance.NetEUR
	}
	if amountCents <= 0 {
		return 0, "", fmt.Errorf("invalid credit amount: %d cents", amountCents)
	}

	queries := purserdb.New(dbTx)
	standing, err := LockPrepaidStandingTx(ctx, dbTx, wallet.TenantID)
	if err != nil {
		return 0, "", fmt.Errorf("lock subscription before credit: %w", err)
	}
	err = queries.EnsurePrepaidBalanceRow(ctx, purserdb.EnsurePrepaidBalanceRowParams{TenantID: wallet.TenantID, Currency: currency})
	if err != nil {
		return 0, "", fmt.Errorf("failed to initialize prepaid balance: %w", err)
	}

	newBalance, err := queries.AddPrepaidBalance(ctx, purserdb.AddPrepaidBalanceParams{
		AmountCents: amountCents, TenantID: wallet.TenantID, Currency: currency,
	})
	if err != nil {
		return 0, "", fmt.Errorf("failed to update prepaid balance: %w", err)
	}
	if _, err = standing.SettleTx(ctx, dbTx); err != nil {
		return 0, "", fmt.Errorf("set subscription status from balance: %w", err)
	}

	// Record transaction in audit trail
	transactionID := uuid.New()
	err = queries.InsertBalanceTransaction(ctx, purserdb.InsertBalanceTransactionParams{
		ID: transactionID, TenantID: wallet.TenantID, AmountCents: amountCents, BalanceAfterCents: newBalance,
		TransactionType: "topup", Description: sql.NullString{String: fmt.Sprintf("Crypto top-up via %s (%s)", wallet.Asset, tx.Hash), Valid: true},
		ReferenceID: sql.NullString{String: wallet.ID, Valid: true}, ReferenceType: sql.NullString{String: "crypto_payment", Valid: true},
		CreatedAt: sql.NullTime{Time: now, Valid: true},
	})
	if err != nil {
		return 0, "", fmt.Errorf("failed to record balance transaction: %w", err)
	}

	if wallet.TaxProfile.TaxAssessment != nil && wallet.TaxProfile.TaxAssessment.PolicyVersion == billing.CurrentCryptoTopupTaxPolicy {
		if err = issueCryptoAdvanceTx(ctx, dbTx, wallet.TenantID, "crypto_payment", tx.Hash, transactionID.String(), wallet.TaxProfile, wallet.TaxDocumentKind, advanceCash, now, newBalance-amountCents); err != nil {
			return 0, "", err
		}
	}

	// Persist the credited amount + currency on the wallet so GetCryptoTopup
	// can render it without recomputing from the on-chain receipt.
	rowsAffected, err := queries.SetCryptoWalletCreditedAmount(ctx, purserdb.SetCryptoWalletCreditedAmountParams{
		AmountCents: sql.NullInt64{Int64: amountCents, Valid: true}, Currency: sql.NullString{String: currency, Valid: true},
		WalletID: wallet.ID, TenantID: wallet.TenantID,
	})
	if err != nil {
		return 0, "", fmt.Errorf("failed to update credited amount on wallet: %w", err)
	}
	if rowsAffected == 0 {
		return 0, "", fmt.Errorf("credited wallet update matched no tenant-scoped row")
	}

	return amountCents, currency, nil
}

// Block explorer API transaction fetching (multi-chain support)

// getETHTransactions fetches native ETH transactions for any supported network
func (cm *CryptoMonitor) getETHTransactions(ctx context.Context, network NetworkConfig, address string) ([]CryptoTransaction, error) {
	apiKey := network.GetExplorerAPIKey()
	if apiKey == "" {
		return nil, fmt.Errorf("%s API key not configured", network.ExplorerAPIEnv)
	}

	url := fmt.Sprintf(
		"%s?chainid=%d&module=account&action=txlist&address=%s&startblock=0&endblock=999999999&sort=desc&apikey=%s",
		network.ExplorerAPIURL, network.ChainID, address, apiKey,
	)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create ETH explorer request for %s: %w", network.Name, err)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch ETH transactions on %s: %w", network.Name, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("%s API returned status %d", network.DisplayName, resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response: %w", err)
	}

	var result struct {
		Status string `json:"status"`
		Result []struct {
			Hash          string `json:"hash"`
			To            string `json:"to"`
			Value         string `json:"value"`
			Confirmations string `json:"confirmations"`
			BlockNumber   string `json:"blockNumber"`
			TimeStamp     string `json:"timeStamp"`
		} `json:"result"`
	}

	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("failed to parse response: %w", err)
	}

	var transactions []CryptoTransaction
	for _, tx := range result.Result {
		if strings.EqualFold(tx.To, address) && tx.Value != "0" {
			confirmations, _ := strconv.Atoi(tx.Confirmations)
			blockNumber, _ := strconv.ParseInt(tx.BlockNumber, 10, 64)
			timestamp, _ := strconv.ParseInt(tx.TimeStamp, 10, 64)
			transactions = append(transactions, CryptoTransaction{
				Hash:          tx.Hash,
				To:            tx.To,
				Value:         tx.Value,
				Confirmations: confirmations,
				BlockNumber:   blockNumber,
				BlockTime:     time.Unix(timestamp, 0),
			})
		}
	}

	return transactions, nil
}

// getUSDCTransactionsForNetwork fetches USDC token transactions for a specific network
func (cm *CryptoMonitor) getUSDCTransactionsForNetwork(ctx context.Context, network NetworkConfig, address string) ([]CryptoTransaction, error) {
	if network.USDCContract == "" {
		return nil, fmt.Errorf("USDC not available on %s", network.Name)
	}
	return cm.getERC20TransactionsForNetwork(ctx, network, address, network.USDCContract)
}

// getERC20TransactionsForNetwork fetches ERC20 token transactions for a specific network
func (cm *CryptoMonitor) getERC20TransactionsForNetwork(ctx context.Context, network NetworkConfig, address, contractAddress string) ([]CryptoTransaction, error) {
	apiKey := network.GetExplorerAPIKey()
	if apiKey == "" {
		return nil, fmt.Errorf("%s API key not configured", network.ExplorerAPIEnv)
	}

	url := fmt.Sprintf(
		"%s?chainid=%d&module=account&action=tokentx&contractaddress=%s&address=%s&page=1&offset=100&sort=desc&apikey=%s",
		network.ExplorerAPIURL, network.ChainID, contractAddress, address, apiKey,
	)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create %s explorer request: %w", network.Name, err)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch ERC20 transactions on %s: %w", network.Name, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("%s API returned status %d", network.DisplayName, resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response: %w", err)
	}

	var result struct {
		Status  string `json:"status"`
		Message string `json:"message"`
		Result  []struct {
			Hash          string `json:"hash"`
			From          string `json:"from"`
			To            string `json:"to"`
			Value         string `json:"value"`
			Confirmations string `json:"confirmations"`
			BlockNumber   string `json:"blockNumber"`
			TimeStamp     string `json:"timeStamp"`
		} `json:"result"`
	}

	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("failed to parse response: %w", err)
	}

	var transactions []CryptoTransaction
	for _, tx := range result.Result {
		if strings.EqualFold(tx.To, address) && tx.Value != "0" {
			confirmations, _ := strconv.Atoi(tx.Confirmations)
			blockNumber, _ := strconv.ParseInt(tx.BlockNumber, 10, 64)
			timestamp, _ := strconv.ParseInt(tx.TimeStamp, 10, 64)
			transactions = append(transactions, CryptoTransaction{
				Hash:          tx.Hash,
				From:          tx.From,
				To:            tx.To,
				Value:         tx.Value,
				Confirmations: confirmations,
				BlockNumber:   blockNumber,
				BlockTime:     time.Unix(timestamp, 0),
			})
		}
	}

	return transactions, nil
}

// Amount parsing

func (cm *CryptoMonitor) parseTransactionAmount(value string, asset string) (float64, error) {
	switch asset {
	case "ETH":
		return cm.parseEthereumAmount(value)
	case "USDC":
		return cm.parseTokenAmount(value, "USDC")
	case "LPT":
		return cm.parseTokenAmount(value, "LPT")
	default:
		return 0, fmt.Errorf("unknown asset: %s", asset)
	}
}

// parseTransactionBaseUnits decodes the on-chain `value` field (always base
// units encoded as a decimal string from Etherscan/Arbiscan) into an exact
// *big.Int. Use this for any monetary comparison or persistence; the float
// helpers above are reserved for non-authoritative display values.
func parseTransactionBaseUnits(value string) (*big.Int, error) {
	n := new(big.Int)
	if _, ok := n.SetString(value, 10); !ok {
		return nil, fmt.Errorf("invalid base-units value: %s", value)
	}
	return n, nil
}

func (cm *CryptoMonitor) parseEthereumAmount(value string) (float64, error) {
	wei := new(big.Int)
	wei, ok := wei.SetString(value, 10)
	if !ok {
		return 0, fmt.Errorf("invalid wei value: %s", value)
	}

	// 1 ETH = 10^18 wei
	ethFloat := new(big.Float).SetInt(wei)
	divisor := new(big.Float).SetFloat64(1e18)
	ethFloat.Quo(ethFloat, divisor)

	result, _ := ethFloat.Float64()
	return result, nil
}

func (cm *CryptoMonitor) parseTokenAmount(value string, asset string) (float64, error) {
	tokenValue := new(big.Int)
	tokenValue, ok := tokenValue.SetString(value, 10)
	if !ok {
		return 0, fmt.Errorf("invalid token value: %s", value)
	}

	var decimals int
	switch asset {
	case "USDC":
		decimals = 6
	case "LPT":
		decimals = 18
	default:
		return 0, fmt.Errorf("unknown token: %s", asset)
	}

	tokenFloat := new(big.Float).SetInt(tokenValue)
	divisor := new(big.Float).SetFloat64(math.Pow(10, float64(decimals)))
	tokenFloat.Quo(tokenFloat, divisor)

	result, _ := tokenFloat.Float64()
	return result, nil
}
