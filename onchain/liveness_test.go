package onchain

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
)

// fakeNode answers the JSON-RPC calls used by the switcher.
func fakeNode(t *testing.T, chainIDHex string, failNonce bool) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		result := `"0x0"`
		switch req.Method {
		case "eth_chainId":
			result = `"` + chainIDHex + `"`
		case "eth_blockNumber":
			result = `"0x10"`
		case "eth_getTransactionCount":
			if failNonce {
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":` + string(req.ID) + `,"error":{"code":-32000,"message":"boom"}}`))
				return
			}
			result = `"0x5"`
		}
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":` + string(req.ID) + `,"result":` + result + `}`))
	}))
}

func newTestSwitcher(t *testing.T, livenessURL, mainURL, anvilURL string, panics *[]string) *RPCSwitcher {
	t.Helper()
	key, _ := crypto.GenerateKey()
	initial, err := ethclient.Dial(mainURL)
	if err != nil {
		t.Fatal(err)
	}
	s := NewRPCSwitcher(livenessURL, mainURL, mainURL, anvilURL, "0x0000000000000000000000000000000000000001", 1050, key,
		Endpoints{Conn: initial, ConnBackup: initial})
	s.panicFn = func(msg string) { *panics = append(*panics, msg) }
	return s
}

func TestSwitchOnLiveness(t *testing.T) {
	main := fakeNode(t, "0x41a", false) // 1050
	anvil := fakeNode(t, "0x41a", false)
	defer main.Close()
	defer anvil.Close()

	var live atomic.Bool
	live.Store(true)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"chainId":1050,"live":` + map[bool]string{true: "true", false: "false"}[live.Load()] +
			`,"blockNumber":64495263,"ageSeconds":1,"checkedAt":"2026-11-23T10:45:57.028682082Z"}`))
	}))
	defer api.Close()

	var panics []string
	s := newTestSwitcher(t, api.URL, main.URL, anvil.URL, &panics)
	initial := s.Endpoints().Conn

	s.checkOnce(context.Background())
	if s.Endpoints().Conn != initial || s.onAnvil {
		t.Fatal("must stay on mainnet while live")
	}

	live.Store(false)
	s.checkOnce(context.Background())
	if !s.onAnvil || s.Endpoints().Conn == initial {
		t.Fatal("must switch to anvil when down")
	}
	if !s.Endpoints().UsingBackupNode || s.Endpoints().Conn != s.Endpoints().ConnBackup {
		t.Fatal("anvil mode must use anvil for primary and backup")
	}

	live.Store(true)
	s.checkOnce(context.Background())
	if s.onAnvil {
		t.Fatal("must switch back to mainnet")
	}
	if len(panics) != 0 {
		t.Fatalf("unexpected panic: %v", panics)
	}
}

func TestAPIFailureKeepsCurrentRPC(t *testing.T) {
	main := fakeNode(t, "0x41a", false)
	defer main.Close()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) }))
	defer api.Close()
	var panics []string
	s := newTestSwitcher(t, api.URL, main.URL, main.URL, &panics)
	s.checkOnce(context.Background())
	if s.onAnvil {
		t.Fatal("API errors must not trigger a switch")
	}
}

func TestChainIDMismatchDoesNotSwitch(t *testing.T) {
	main := fakeNode(t, "0x41a", false)
	anvil := fakeNode(t, "0x7a69", false) // 31337
	defer main.Close()
	defer anvil.Close()
	var panics []string
	s := newTestSwitcher(t, "", main.URL, anvil.URL, &panics)
	if err := s.switchTo(true); err == nil || !strings.Contains(err.Error(), "chain id mismatch") {
		t.Fatalf("expected chain id mismatch, got %v", err)
	}
	if s.onAnvil {
		t.Fatal("must not switch on chain id mismatch")
	}
}

func TestStateResetFailurePanics(t *testing.T) {
	main := fakeNode(t, "0x41a", false)
	anvil := fakeNode(t, "0x41a", true) // nonce queries fail
	defer main.Close()
	defer anvil.Close()
	var panics []string
	s := newTestSwitcher(t, "", main.URL, anvil.URL, &panics)
	_ = s.switchTo(true)
	if len(panics) != 1 {
		t.Fatalf("expected panic on failed state reset, got %v", panics)
	}
}

func TestNonceErrorAfterSwitchPanics(t *testing.T) {
	var panics []string
	s := &RPCSwitcher{panicFn: func(m string) { panics = append(panics, m) }}

	s.ReportUpdateResult(errors.New("nonce too low")) // no switch pending: ignored
	if len(panics) != 0 {
		t.Fatal("must only panic after a switch")
	}
	s.awaitingUpdate = true
	s.ReportUpdateResult(errors.New("some other error"))
	if len(panics) != 0 {
		t.Fatal("non-nonce errors must not panic")
	}
	s.ReportUpdateResult(errors.New("nonce too low: next nonce 7, tx nonce 3"))
	if len(panics) != 1 {
		t.Fatal("nonce error after switch must panic")
	}
	s.awaitingUpdate = true
	s.ReportUpdateResult(nil)
	if s.awaitingUpdate {
		t.Fatal("successful update must clear the post-switch window")
	}
}

func TestStartOnAnvilSwitchesBackWhenLive(t *testing.T) {
	main := fakeNode(t, "0x41a", false)
	anvil := fakeNode(t, "0x41a", false)
	defer main.Close()
	defer anvil.Close()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"chainId":1050,"live":true,"blockNumber":1,"ageSeconds":1,"checkedAt":"2026-11-23T10:45:57Z"}`))
	}))
	defer api.Close()

	key, _ := crypto.GenerateKey()
	initial, _ := ethclient.Dial(anvil.URL)
	s := NewRPCSwitcher(api.URL, main.URL, main.URL, anvil.URL, "0x0000000000000000000000000000000000000001", 1050, key,
		Endpoints{Conn: initial, ConnBackup: initial, UsingBackupNode: true})
	if !s.onAnvil {
		t.Fatal("must start in anvil mode")
	}
	s.checkOnce(context.Background())
	if s.onAnvil || s.Endpoints().UsingBackupNode {
		t.Fatal("must switch to mainnet once live")
	}
}

func TestFetchLiveness(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"chainId":1050,"live":false,"blockNumber":64495263,"ageSeconds":1,"checkedAt":"2026-11-23T10:45:57.028682082Z"}`))
	}))
	defer api.Close()
	resp, err := FetchLiveness(context.Background(), api.URL)
	if err != nil || resp.Live || resp.ChainID != 1050 || resp.BlockNumber != 64495263 {
		t.Fatalf("unexpected: %+v, %v", resp, err)
	}
	if _, err := FetchLiveness(context.Background(), "http://127.0.0.1:1"); err == nil {
		t.Fatal("expected error for unreachable API")
	}
}
