package chequebook

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/ethersphere/bee/v2/pkg/log"
)

func TestDeployedTopic(t *testing.T) {
	t.Parallel()

	want := common.HexToHash("0xc0ffc525a1c7689549d7f79b49eca900e61ac49b43d977f680bcc3b36224c004")
	if deployedTopic != want {
		t.Errorf("got topic %s, want %s", deployedTopic, want)
	}
}

func TestScanTilesRange(t *testing.T) {
	t.Parallel()

	b := &fakeBackend{chequebooks: onePerBlock(50, 1200), maxLogs: 60}

	got, err := scan(context.Background(), b, testFactory, 100, 1099, 250, log.Noop)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}

	if len(got) != 1000 {
		t.Fatalf("got %d addresses, want 1000", len(got))
	}
	for i, a := range got {
		if want := testAddress(100 + i); a != want {
			t.Fatalf("address %d is %s, want %s", i, a, want)
		}
	}

	next := uint64(100)
	for _, r := range b.accepted {
		if r.from != next {
			t.Fatalf("range starts at %d, want %d (ranges %v)", r.from, next, b.accepted)
		}
		next = r.to + 1
	}
	if next != 1100 {
		t.Errorf("ranges end at %d, want 1099", next-1)
	}
}

func TestScanGrowsRangeBack(t *testing.T) {
	t.Parallel()

	b := &fakeBackend{chequebooks: onePerBlock(100, 199), maxLogs: 20}

	if _, err := scan(context.Background(), b, testFactory, 100, 5000, 250, log.Noop); err != nil {
		t.Fatalf("scan: %v", err)
	}

	for _, r := range b.accepted {
		if size := r.to - r.from + 1; size == 250 {
			return
		} else if size > 250 {
			t.Fatalf("range %v is larger than the limit", r)
		}
	}
	t.Errorf("no range grew back to the limit: %v", b.accepted)
}

func TestScanFailsOnSingleRejectedBlock(t *testing.T) {
	t.Parallel()

	b := &fakeBackend{filterErr: func(uint64, uint64) error {
		return fakeRPCError{code: -32602, msg: "invalid params"}
	}}

	_, err := scan(context.Background(), b, testFactory, 100, 1099, 250, log.Noop)
	if err == nil || !strings.Contains(err.Error(), "100-100") {
		t.Errorf("got error %v, want one naming block 100", err)
	}
	if b.queries > 10 {
		t.Errorf("made %d queries, want at most 10", b.queries)
	}
}

func TestScanStopsOnTransientError(t *testing.T) {
	t.Parallel()

	b := &fakeBackend{filterErr: func(uint64, uint64) error {
		return rpc.HTTPError{StatusCode: 429, Status: "429 Too Many Requests"}
	}}

	_, err := scan(context.Background(), b, testFactory, 100, 1099, 250, log.Noop)
	var httpErr rpc.HTTPError
	if !errors.As(err, &httpErr) {
		t.Errorf("got error %v, want the http error", err)
	}
	if b.queries != 1 {
		t.Errorf("made %d queries, want 1", b.queries)
	}
}

func TestScanRejectsDuplicateAddress(t *testing.T) {
	t.Parallel()

	b := &fakeBackend{chequebooks: []fakeChequebook{
		{block: 100, address: testAddress(1)},
		{block: 900, address: testAddress(1)},
	}}

	if _, err := scan(context.Background(), b, testFactory, 100, 1099, 250, log.Noop); err == nil {
		t.Error("got no error for an address deployed twice")
	}
}

func TestScanRejectsMalformedLog(t *testing.T) {
	t.Parallel()

	b := &fakeBackend{
		chequebooks: onePerBlock(100, 100),
		mutateLog:   func(l *types.Log) { l.Data = l.Data[:31] },
	}

	if _, err := scan(context.Background(), b, testFactory, 100, 1099, 250, log.Noop); err == nil {
		t.Error("got no error for a log with 31 data bytes")
	}
}
