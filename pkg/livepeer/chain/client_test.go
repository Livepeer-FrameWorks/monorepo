package chain

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

// The TicketBroker selector must match the deployed contract ABI
// (go-livepeer eth/contracts/ticketBroker.go binds getSenderInfo to 0xe1a589da).
func TestGetSenderInfoSelectorMatchesSignature(t *testing.T) {
	want := crypto.Keccak256([]byte("getSenderInfo(address)"))[:4]
	if hex.EncodeToString(want) != "e1a589da" {
		t.Fatalf("keccak(getSenderInfo(address))[:4] = %x, want e1a589da", want)
	}
	if hex.EncodeToString(getSenderInfoSelector) != hex.EncodeToString(want) {
		t.Fatalf("getSenderInfoSelector = %x, want %x", getSenderInfoSelector, want)
	}
}

func TestClientReadsBalanceAndSenderInfo(t *testing.T) {
	address := "0x1111111111111111111111111111111111111111"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatal(err)
		}
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "eth_getBalance":
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0xde0b6b3a7640000"}`))
		case "eth_call":
			var call map[string]string
			if err := json.Unmarshal(req.Params[0], &call); err != nil {
				t.Fatal(err)
			}
			wantData := "0xe1a589da" + hex.EncodeToString(common.LeftPadBytes(common.HexToAddress(address).Bytes(), 32))
			if call["to"] != TicketBrokerAddress || call["data"] != wantData {
				t.Fatalf("unexpected eth_call: %#v", call)
			}
			words := make([]byte, 128)
			copy(words[31:32], []byte{2})
			copy(words[63:64], []byte{7})
			copy(words[95:96], []byte{3})
			copy(words[127:128], []byte{1})
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x` + hex.EncodeToString(words) + `"}`))
		default:
			t.Fatalf("unexpected RPC method %s", req.Method)
		}
	}))
	defer server.Close()

	client := NewClient(server.URL, server.Client())
	balance, err := client.ETHBalance(context.Background(), address)
	if err != nil || balance.Cmp(new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)) != 0 {
		t.Fatalf("balance=%v err=%v", balance, err)
	}
	info, err := client.GetSenderInfo(context.Background(), address)
	if err != nil {
		t.Fatal(err)
	}
	if info.Deposit.Int64() != 2 || info.WithdrawRound.Int64() != 7 || info.Reserve.Int64() != 3 || info.ClaimedInCurrentRound.Int64() != 1 {
		t.Fatalf("unexpected sender info: %+v", info)
	}
}

func TestClientRejectsRPCErrorAndShortSenderInfo(t *testing.T) {
	address := "0x1111111111111111111111111111111111111111"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x00"}`))
	}))
	defer server.Close()
	if _, err := NewClient(server.URL, server.Client()).GetSenderInfo(context.Background(), address); err == nil {
		t.Fatal("accepted truncated getSenderInfo response")
	}
}

func TestClientDoesNotWaitForASilentEndpoint(t *testing.T) {
	previous := callTimeout
	callTimeout = 100 * time.Millisecond
	t.Cleanup(func() { callTimeout = previous })
	stop := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-stop }))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(stop) })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err := NewClient(server.URL, nil).ETHBalance(ctx, "0x1111111111111111111111111111111111111111")
	if !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
		t.Fatalf("balance from a silent endpoint = %v (caller context %v), want the call's own timeout", err, ctx.Err())
	}
}
