//nolint:govet,sqlclosecheck // Transactional reversal branches deliberately use local error scopes; rows close before RPC work.
package handlers

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"frameworks/api_billing/internal/database/purserdb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/database"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"github.com/google/uuid"
)

const (
	// cryptoCanonicalityBatchSize bounds the deposits one pass rechecks.
	cryptoCanonicalityBatchSize = 100

	// cryptoRecheckHeaders is how many block headers one request asks for; public
	// endpoints refuse the rate of much larger batches.
	cryptoRecheckHeaders = 25

	// A finalized block practically never changes, and if it does, that shows
	// soon after it was finalized. So a deposit is checked every 10 minutes on
	// the day it was credited, and once a day from then on.
	cryptoRecheckRecent         = 24 * time.Hour
	cryptoRecheckRecentInterval = 10 * time.Minute
	cryptoRecheckInterval       = 24 * time.Hour

	// cryptoRecheckUnreadRetry is when an older deposit whose block could not be
	// read is due again; a recent one is due after its normal interval. Until
	// then the pass reads other deposits instead.
	cryptoRecheckUnreadRetry = time.Hour
)

// reconcileAllocatedDepositCanonicality revisits credited deposits instead of
// assuming a consensus-labelled finalized block can never change. The time of
// each check is stored, so restarts do not repeat checks.
//
// A credit is reversed only when a quorum of the endpoints agrees on another
// hash for its block. A block that cannot be read proves nothing: its deposit
// stays as it is, unchecked, and the pass goes on with the others and reports
// the failure at the end. A rate limit ends the pass.
func (cm *CryptoMonitor) reconcileAllocatedDepositCanonicality(ctx context.Context, network NetworkConfig) error {
	scan := cm.networkScan(network.Name)
	now := time.Now()
	queries := purserdb.New(cm.db)
	deposits, err := queries.ListAllocatedDepositsForCanonicalityCheck(ctx, purserdb.ListAllocatedDepositsForCanonicalityCheckParams{
		Network: network.Name, SkipIds: scan.unread.skip(now), RowLimit: cryptoCanonicalityBatchSize,
		RecentSeconds: cryptoRecheckRecent.Seconds(), RecentIntervalSeconds: cryptoRecheckRecentInterval.Seconds(),
		IntervalSeconds: cryptoRecheckInterval.Seconds(),
	})
	if err != nil {
		return fmt.Errorf("load allocated deposits for canonicality check: %w", err)
	}
	byBlock := map[int64][]purserdb.ListAllocatedDepositsForCanonicalityCheckRow{}
	var blocks []int64
	for _, deposit := range deposits {
		if byBlock[deposit.BlockNumber] == nil {
			blocks = append(blocks, deposit.BlockNumber)
		}
		byBlock[deposit.BlockNumber] = append(byBlock[deposit.BlockNumber], deposit)
	}

	readCtx, cancel := context.WithTimeout(ctx, cryptoCheckBudget)
	defer cancel()
	var firstErr error
	failed := 0
	fail := func(deposit purserdb.ListAllocatedDepositsForCanonicalityCheckRow, err error) {
		retry := cryptoRecheckUnreadRetry
		if deposit.Recent {
			retry = cryptoRecheckRecentInterval
		}
		scan.unread.add(deposit.ID, now.Add(retry))
		failed++
		if firstErr == nil {
			firstErr = err
		}
	}
	for batch := range slices.Chunk(blocks, cryptoRecheckHeaders) {
		if readCtx.Err() != nil {
			break
		}
		reads, limited := cm.quorumBlockHashes(readCtx, network, batch)
		for index, block := range batch {
			read := reads[index]
			if read.err != nil && limited != nil && read.undecided {
				continue
			}
			for _, deposit := range byBlock[block] {
				err := read.err
				switch {
				case err != nil:
					err = fmt.Errorf("recheck allocated deposit block %d: %w", block, err)
				case strings.EqualFold(read.hash, deposit.BlockHash):
					err = queries.TouchAllocatedDepositCanonicality(ctx, purserdb.TouchAllocatedDepositCanonicalityParams{EventID: deposit.ID, BlockHash: deposit.BlockHash})
					if err != nil {
						err = fmt.Errorf("record allocated deposit canonicality check: %w", err)
					}
				default:
					err = cm.reverseAllocatedDeposit(ctx, deposit.ID, deposit.BlockHash, read.hash)
					if err != nil {
						err = fmt.Errorf("reverse reorged deposit %s: %w", deposit.ID, err)
					}
				}
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if err != nil {
					fail(deposit, err)
				}
			}
		}
		if limited != nil {
			return fmt.Errorf("recheck of allocated deposits stopped: %w", limited)
		}
	}
	if firstErr != nil {
		return fmt.Errorf("%d of %d allocated deposits not rechecked, first: %w", failed, len(deposits), firstErr)
	}
	return nil
}

// blockHashRead is the outcome of reading one block's hash through the quorum.
type blockHashRead struct {
	hash string
	err  error
	// undecided means the endpoints that refused the read for its rate could
	// still have completed a quorum.
	undecided bool
}

// quorumBlockHashes reads the hashes of several blocks from every endpoint at
// once and decides each block on its own, so that a block some endpoint does not
// serve leaves the others decided. When a rate limit kept a block undecided it
// also returns that refusal.
func (cm *CryptoMonitor) quorumBlockHashes(ctx context.Context, network NetworkConfig, blocks []int64) ([]blockHashRead, error) {
	reads := make([]blockHashRead, len(blocks))
	endpoints, need, err := configuredEndpoints(network)
	if err != nil {
		for index := range reads {
			reads[index].err = err
		}
		return reads, nil
	}
	readCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	answers := askEndpoints(readCtx, cm.quorumSource(), network, endpoints, func(ctx context.Context, endpoint string) ([]blockHashRead, error) {
		return cm.endpointBlockHashes(ctx, endpoint, blocks)
	})

	counts := make([]map[string]int, len(blocks))
	failures := make([][]error, len(blocks))
	for index := range counts {
		counts[index] = map[string]int{}
	}
	var limited error
	limitedEndpoints := 0
	for outstanding := len(endpoints); outstanding > 0; {
		answer := <-answers
		outstanding--
		if _, ok := rateLimitOf(answer.err); answer.err != nil && ok {
			limited = answer.err
			limitedEndpoints++
		}
		open := 0
		for index := range blocks {
			switch {
			case answer.err != nil:
				failures[index] = append(failures[index], answer.err)
			case answer.value[index].err != nil:
				failures[index] = append(failures[index], answer.value[index].err)
			default:
				hash := strings.ToLower(answer.value[index].hash)
				counts[index][hash]++
				if counts[index][hash] >= need {
					reads[index].hash = hash
				}
			}
			if reads[index].hash == "" && mostVotes(counts[index])+outstanding >= need {
				open++
			}
		}
		if open == 0 {
			break
		}
	}

	stopped := false
	for index, block := range blocks {
		if len(counts[index]) > 1 {
			cryptoRPCDisagreements.Inc()
		}
		if reads[index].hash != "" {
			continue
		}
		reads[index].undecided = mostVotes(counts[index])+limitedEndpoints >= need
		stopped = stopped || reads[index].undecided
		if len(endpoints) == 1 {
			reads[index].err = failures[index][0]
			continue
		}
		reads[index].err = newRPCQuorumError(network, fmt.Sprintf("block %d", block), len(endpoints), need, counts[index], failures[index])
	}
	if !stopped {
		limited = nil
	}
	return reads, limited
}

func mostVotes(counts map[string]int) int {
	most := 0
	for _, count := range counts {
		most = max(most, count)
	}
	return most
}

// endpointBlockHashes reads the blocks' hashes from one endpoint. A block the
// endpoint does not serve fails alone, also when the endpoint refuses the whole
// request because of it.
func (cm *CryptoMonitor) endpointBlockHashes(ctx context.Context, endpoint string, blocks []int64) ([]blockHashRead, error) {
	reads := make([]blockHashRead, len(blocks))
	headers := make([]*rpcBlockHeader, len(blocks))
	calls := make([]RPCBatchCall, len(blocks))
	for index, block := range blocks {
		calls[index] = RPCBatchCall{
			Method: "eth_getBlockByNumber", Params: []any{fmt.Sprintf("0x%x", block), false},
			Result: &headers[index], Err: &reads[index].err,
		}
	}
	if err := cm.rpc.BatchCallEndpoint(ctx, endpoint, calls); err != nil {
		var refusal *rpcError
		if !errors.As(err, &refusal) || refusal.code == 0 || refusal.rateLimited() || refusal.status == http.StatusUnauthorized {
			return nil, err
		}
		if len(blocks) == 1 {
			return []blockHashRead{{err: err}}, nil
		}
		middle := len(blocks) / 2
		left, leftErr := cm.endpointBlockHashes(ctx, endpoint, blocks[:middle])
		if leftErr != nil {
			return nil, leftErr
		}
		right, rightErr := cm.endpointBlockHashes(ctx, endpoint, blocks[middle:])
		if rightErr != nil {
			return nil, rightErr
		}
		return append(left, right...), nil
	}
	for index, header := range headers {
		if reads[index].err != nil {
			continue
		}
		if header == nil {
			reads[index].err = errRPCResultNull
			continue
		}
		if number, err := parseRPCInt64(header.Number); err != nil || number != blocks[index] || header.Hash == "" {
			reads[index].err = fmt.Errorf("RPC returned no usable header for block %d", blocks[index])
			continue
		}
		reads[index].hash = header.Hash
	}
	return reads, nil
}

type allocatedDepositReversal struct {
	network        string
	tenantID       string
	purpose        string
	invoiceID      sql.NullString
	creditedCents  sql.NullInt64
	creditCurrency sql.NullString
	walletID       string
	txHash         sql.NullString
}

func (cm *CryptoMonitor) reverseAllocatedDeposit(ctx context.Context, eventID, oldBlockHash, canonicalBlockHash string) error {
	var reversal allocatedDepositReversal
	err := database.WithRetryablePostgresTx(ctx, cm.db, nil, func(tx *sql.Tx) error {
		queries := purserdb.New(tx)
		row, err := queries.LockAllocatedDepositReversal(ctx, eventID)
		if err != nil {
			return err
		}
		reversal = allocatedDepositReversal{
			network: row.Network, tenantID: row.TenantID, purpose: row.Purpose,
			invoiceID:     sql.NullString{String: row.InvoiceID, Valid: row.InvoiceID != ""},
			creditedCents: row.CreditedAmountCents, creditCurrency: row.CreditedAmountCurrency,
			walletID: row.WalletID, txHash: row.TxHash,
		}
		if row.EventStatus != "allocated" || !row.Canonical {
			return errTxReadOnlyExit
		}

		switch reversal.purpose {
		case "prepaid":
			if err := reverseCryptoPrepaidDepositTx(ctx, tx, eventID, oldBlockHash, canonicalBlockHash, reversal); err != nil {
				return err
			}
		case "invoice":
			if err := reverseCryptoInvoiceDepositTx(ctx, tx, eventID, oldBlockHash, canonicalBlockHash, reversal); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unsupported crypto wallet purpose %q", reversal.purpose)
		}

		affected, err := queries.MarkAllocatedDepositReorged(ctx, eventID)
		if err != nil {
			return err
		}
		if affected != 1 {
			return fmt.Errorf("allocated deposit changed concurrently")
		}
		if err := queries.MarkReorgedCryptoWalletForReview(ctx, purserdb.MarkReorgedCryptoWalletForReviewParams{
			WalletID: reversal.walletID, TenantID: reversal.tenantID,
		}); err != nil {
			return err
		}
		return emitBillingEventTx(ctx, tx, eventCryptoDepositReorg, reversal.tenantID, "crypto_deposit_event", eventID, &ipcpb.BillingEvent{
			Status: "allocated deposit reorged and reversed", Provider: "crypto", TxHash: reversal.txHash.String,
		})
	})
	if errors.Is(err, errTxReadOnlyExit) {
		return nil
	}
	if err != nil {
		return err
	}

	cm.logger.WithFields(logging.Fields{
		"event_id": eventID, "tenant_id": reversal.tenantID,
		"wallet_id": reversal.walletID, "old_block_hash": oldBlockHash,
		"canonical_block_hash": canonicalBlockHash,
	}).Error("Reversed allocated crypto deposit after canonical block mismatch")
	if cm.metrics != nil && cm.metrics.CryptoDepositReorgs != nil {
		cm.metrics.CryptoDepositReorgs.WithLabelValues(reversal.network, reversal.purpose).Inc()
	}
	return nil
}

func reverseCryptoPrepaidDepositTx(ctx context.Context, tx *sql.Tx, eventID, oldBlockHash, canonicalBlockHash string, reversal allocatedDepositReversal) error {
	if !reversal.creditedCents.Valid || reversal.creditedCents.Int64 <= 0 || !reversal.creditCurrency.Valid {
		return fmt.Errorf("prepaid wallet has no persisted credit")
	}
	queries := purserdb.New(tx)
	original, err := queries.LockCryptoTopupBalanceTransaction(ctx, purserdb.LockCryptoTopupBalanceTransactionParams{
		TenantID: reversal.tenantID, ReferenceType: sql.NullString{String: "crypto_payment", Valid: true}, ReferenceID: reversal.walletID,
	})
	if err != nil {
		return fmt.Errorf("load original crypto credit: %w", err)
	}
	if original.AmountCents != reversal.creditedCents.Int64 {
		return fmt.Errorf("persisted wallet credit does not match balance transaction")
	}
	exists, err := queries.CryptoReversalBalanceTransactionExists(ctx, purserdb.CryptoReversalBalanceTransactionExistsParams{
		TenantID: reversal.tenantID, ReferenceType: sql.NullString{String: "crypto_reorg", Valid: true}, ReferenceID: eventID,
	})
	if err != nil {
		return err
	}
	if exists {
		return nil
	}
	newBalance, err := queries.AddPrepaidBalance(ctx, purserdb.AddPrepaidBalanceParams{
		AmountCents: -reversal.creditedCents.Int64, TenantID: reversal.tenantID, Currency: reversal.creditCurrency.String,
	})
	if err != nil {
		return err
	}
	err = queries.InsertCryptoReversalBalanceTransaction(ctx, purserdb.InsertCryptoReversalBalanceTransactionParams{
		ID: uuid.NewString(), TenantID: reversal.tenantID, AmountCents: -reversal.creditedCents.Int64, BalanceAfterCents: newBalance,
		Description: sql.NullString{String: "Crypto deposit reversed after finalized-block canonicality failure", Valid: true},
		ReferenceID: eventID, ReferenceType: sql.NullString{String: "crypto_reorg", Valid: true},
		Reason:                sql.NullString{String: "allocated deposit block is no longer canonical", Valid: true},
		EvidenceRef:           sql.NullString{String: fmt.Sprintf("old=%s canonical=%s", oldBlockHash, canonicalBlockHash), Valid: true},
		ReversesTransactionID: original.ID,
	})
	if err != nil {
		return err
	}
	if !reversal.txHash.Valid {
		return nil
	}
	if err = queries.RevokeCryptoAdvanceFundingLot(ctx, purserdb.RevokeCryptoAdvanceFundingLotParams{TenantID: reversal.tenantID, SourceReferenceType: "crypto_payment", SourceReferenceID: reversal.txHash.String}); err != nil {
		return err
	}
	return queries.InsertReorgedCryptoTopupCreditNote(ctx, purserdb.InsertReorgedCryptoTopupCreditNoteParams{
		EventID: eventID, TxHash: reversal.txHash.String, TenantID: reversal.tenantID,
		SupplierSnapshot: DocumentSupplierSnapshot(),
	})
}

func reverseCryptoInvoiceDepositTx(ctx context.Context, tx *sql.Tx, eventID, oldBlockHash, canonicalBlockHash string, reversal allocatedDepositReversal) error {
	if !reversal.invoiceID.Valid || !reversal.txHash.Valid {
		return fmt.Errorf("invoice wallet has no invoice or transaction reference")
	}
	queries := purserdb.New(tx)
	payment, err := queries.LockConfirmedCryptoInvoicePayment(ctx, purserdb.LockConfirmedCryptoInvoicePaymentParams{
		InvoiceID: reversal.invoiceID.String, TxHash: reversal.txHash,
	})
	if err != nil {
		return fmt.Errorf("load confirmed crypto invoice payment: %w", err)
	}
	providerReversalID := "crypto-reorg:" + eventID
	paymentReversalID, err := queries.InsertCryptoReorgPaymentReversal(ctx, purserdb.InsertCryptoReorgPaymentReversalParams{
		TenantID: reversal.tenantID, PaymentID: payment.ID, InvoiceID: reversal.invoiceID.String,
		ProviderReversalID: providerReversalID, AmountCents: payment.AmountCents, Currency: payment.Currency,
		Reason:      sql.NullString{String: "crypto deposit block is no longer canonical", Valid: true},
		EvidenceRef: sql.NullString{String: fmt.Sprintf("old=%s canonical=%s", oldBlockHash, canonicalBlockHash), Valid: true},
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := applyInvoicePaymentReversalTx(ctx, tx, payment.ID, reversal.invoiceID.String, payment.AmountCents, payment.Currency); err != nil {
		return err
	}
	if err := applyOperatorCreditClawbackTx(ctx, tx, reversal.invoiceID.String, paymentReversalID, payment.AmountCents); err != nil {
		return err
	}
	if err := queries.InsertReorgedCryptoInvoiceCreditNote(ctx, purserdb.InsertReorgedCryptoInvoiceCreditNoteParams{
		TenantID: reversal.tenantID, InvoiceID: reversal.invoiceID.String, EventID: eventID,
		AmountCents: payment.AmountCents, Currency: payment.Currency, PaymentID: payment.ID, TxHash: reversal.txHash.String,
		SupplierSnapshot: DocumentSupplierSnapshot(),
	}); err != nil {
		return err
	}
	return reverseCryptoInvoiceOverpaymentTx(ctx, tx, eventID, oldBlockHash, canonicalBlockHash, reversal)
}

func reverseCryptoInvoiceOverpaymentTx(ctx context.Context, tx *sql.Tx, eventID, oldBlockHash, canonicalBlockHash string, reversal allocatedDepositReversal) error {
	if !reversal.creditedCents.Valid || reversal.creditedCents.Int64 <= 0 || !reversal.creditCurrency.Valid {
		return nil
	}
	queries := purserdb.New(tx)
	original, err := queries.LockCryptoTopupBalanceTransaction(ctx, purserdb.LockCryptoTopupBalanceTransactionParams{
		TenantID: reversal.tenantID, ReferenceType: sql.NullString{String: "crypto_invoice_overpayment", Valid: true}, ReferenceID: reversal.walletID,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if original.AmountCents != reversal.creditedCents.Int64 {
		return fmt.Errorf("invoice overpayment credit does not match wallet allocation")
	}
	exists, err := queries.CryptoReversalBalanceTransactionExists(ctx, purserdb.CryptoReversalBalanceTransactionExistsParams{
		TenantID: reversal.tenantID, ReferenceType: sql.NullString{String: "crypto_invoice_overpayment_reorg", Valid: true}, ReferenceID: eventID,
	})
	if err != nil || exists {
		return err
	}
	newBalance, err := queries.AddPrepaidBalance(ctx, purserdb.AddPrepaidBalanceParams{
		AmountCents: -original.AmountCents, TenantID: reversal.tenantID, Currency: reversal.creditCurrency.String,
	})
	if err != nil {
		return err
	}
	return queries.InsertCryptoReversalBalanceTransaction(ctx, purserdb.InsertCryptoReversalBalanceTransactionParams{
		ID: uuid.NewString(), TenantID: reversal.tenantID, AmountCents: -original.AmountCents, BalanceAfterCents: newBalance,
		Description: sql.NullString{String: "Crypto invoice overpayment reversed after canonicality failure", Valid: true},
		ReferenceID: eventID, ReferenceType: sql.NullString{String: "crypto_invoice_overpayment_reorg", Valid: true},
		Reason:                sql.NullString{String: "allocated deposit block is no longer canonical", Valid: true},
		EvidenceRef:           sql.NullString{String: fmt.Sprintf("old=%s canonical=%s", oldBlockHash, canonicalBlockHash), Valid: true},
		ReversesTransactionID: original.ID,
	})
}
