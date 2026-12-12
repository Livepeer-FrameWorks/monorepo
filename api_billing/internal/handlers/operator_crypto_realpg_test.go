//go:build schema_verify

package handlers

import (
	"strings"
	"testing"
	"time"

	"frameworks/api_billing/internal/database/purserdb"
	"github.com/google/uuid"
)

func TestOperatorCryptoDiagnosisReadsDurableStates_RealPG(t *testing.T) {
	db, _ := openLivepeerFundingRealPG(t)
	tenant := uuid.NewString()
	if _, err := db.Exec(`INSERT INTO purser.x402_nonces(network,payer_address,nonce,tenant_id,amount_cents,status,settled_at)
		VALUES ('base','payer','current',$1,500,'confirmed',NOW()),
		       ('base','payer','old',$1,700,'pending',NOW()-INTERVAL '48 hours')`, tenant); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO purser.crypto_deposit_events(network,asset,tx_hash,block_number,block_hash,to_address,amount_base_units,canonical,status)
		VALUES ('base','ETH',$1,1,'block','address',99,true,'observed'),
		       ('base','ETH',$2,1,'block','address',99,false,'observed'),
		       ('base','USDC',$3,1,'block','address',99,true,'confirmed')`, strings.Repeat("1", 64), strings.Repeat("2", 64), strings.Repeat("3", 64)); err != nil {
		t.Fatal(err)
	}
	q := purserdb.New(db)
	payments, err := q.ListOperatorX402Payments(t.Context(), time.Now().Add(-24*time.Hour))
	if err != nil || len(payments) != 1 || payments[0].AmountCents != 500 || payments[0].Status != "confirmed" {
		t.Fatalf("x402 payments: %v, %v", payments, err)
	}
	deposits, err := q.ListOperatorPendingNativeDeposits(t.Context())
	if err != nil || len(deposits) != 1 || deposits[0].DepositCount != 1 || deposits[0].Status != "observed" {
		t.Fatalf("pending native deposits: %v, %v", deposits, err)
	}
}
