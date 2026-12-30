package ethclientwrapper

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

func TestFinalizedBlockNumberQueriesFinalizedTag(t *testing.T) {
	t.Parallel()

	var (
		mu        sync.Mutex
		gotMethod string
		gotParams []any
	)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params []any           `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
			return
		}
		mu.Lock()
		gotMethod = req.Method
		gotParams = req.Params
		mu.Unlock()

		header := types.Header{Number: big.NewInt(100), Difficulty: big.NewInt(0)}
		headerJSON, err := json.Marshal(&header)
		if err != nil {
			t.Errorf("marshal header: %v", err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":%s}`, req.ID, headerJSON)
	}))
	defer server.Close()

	client, err := NewClient(context.Background(), server.URL)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer client.Close()

	got, err := client.FinalizedBlockNumber(context.Background())
	if err != nil {
		t.Fatalf("FinalizedBlockNumber: %v", err)
	}
	if got != 100 {
		t.Errorf("got block %d, want 100", got)
	}

	mu.Lock()
	defer mu.Unlock()
	if gotMethod != "eth_getBlockByNumber" {
		t.Errorf("got method %q, want eth_getBlockByNumber", gotMethod)
	}
	if len(gotParams) != 2 || gotParams[0] != "finalized" || gotParams[1] != false {
		t.Errorf("got params %v, want [finalized false]", gotParams)
	}
}

func TestCallContractRetriesRateLimit(t *testing.T) {
	t.Parallel()

	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if requests.Add(1) <= 2 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":"0x01"}`)
	}))
	defer server.Close()

	client, err := NewClient(context.Background(), server.URL, WithRetry(5, time.Millisecond))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer client.Close()

	got, err := client.CallContract(context.Background(), ethereum.CallMsg{To: &common.Address{}}, big.NewInt(1))
	if err != nil {
		t.Fatalf("CallContract: %v", err)
	}
	if !bytes.Equal(got, []byte{1}) {
		t.Errorf("got %x, want 01", got)
	}
	if n := requests.Load(); n != 3 {
		t.Errorf("made %d requests, want 3", n)
	}
}

func TestCodeAtRetriesRateLimit(t *testing.T) {
	t.Parallel()

	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if requests.Add(1) == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"jsonrpc":"2.0","id":2,"result":"0x6080"}`)
	}))
	defer server.Close()

	client, err := NewClient(context.Background(), server.URL, WithRetry(5, time.Millisecond))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer client.Close()

	got, err := client.CodeAt(context.Background(), common.Address{}, big.NewInt(1))
	if err != nil {
		t.Fatalf("CodeAt: %v", err)
	}
	if !bytes.Equal(got, []byte{0x60, 0x80}) {
		t.Errorf("got %x, want 6080", got)
	}
}

func TestCallContractRunsConcurrently(t *testing.T) {
	t.Parallel()

	var inFlight atomic.Int32
	both := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID json.RawMessage `json:"id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
			return
		}
		if inFlight.Add(1) == 2 {
			close(both)
		}
		select {
		case <-both:
		case <-time.After(2 * time.Second):
			t.Error("the second call was not sent while the first was in flight")
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":"0x01"}`, req.ID)
	}))
	defer server.Close()

	client, err := NewClient(context.Background(), server.URL)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer client.Close()

	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			if _, err := client.CallContract(context.Background(), ethereum.CallMsg{To: &common.Address{}}, big.NewInt(1)); err != nil {
				t.Errorf("CallContract: %v", err)
			}
		})
	}
	wg.Wait()
}

func TestNonceAtRetriesRateLimit(t *testing.T) {
	t.Parallel()

	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if requests.Add(1) == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"jsonrpc":"2.0","id":2,"result":"0x5"}`)
	}))
	defer server.Close()

	client, err := NewClient(context.Background(), server.URL, WithRetry(5, time.Millisecond))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer client.Close()

	got, err := client.NonceAt(context.Background(), common.Address{}, big.NewInt(1))
	if err != nil {
		t.Fatalf("NonceAt: %v", err)
	}
	if got != 5 {
		t.Errorf("got nonce %d, want 5", got)
	}
}
