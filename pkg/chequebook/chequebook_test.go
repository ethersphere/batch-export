package chequebook

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/ethersphere/bee/v2/pkg/log"
)

const testEndBlock = 1000

// newTestBackend returns seven chequebooks, of which 2, 4 and 7 have funds.
// Deployment order differs from the documented output order.
func newTestBackend() *fakeBackend {
	b := &fakeBackend{}
	for i, balance := range []int64{0, 20, 0, 40, 0, 0, 70} {
		n := i + 1
		b.chequebooks = append(b.chequebooks, fakeChequebook{
			block:   uint64(100 + n),
			address: testAddress(n),
			owner:   testAddress(1000 - n/3), // 1, 2 -> 1000; 3, 4, 5 -> 999; 6, 7 -> 998
			balance: balance,
		})
	}
	return b
}

func testOptions() Options {
	return Options{
		Factory:         testFactory,
		StartBlock:      100,
		EndBlock:        testEndBlock,
		BlockRangeLimit: 250,
		BatchSize:       2,
		Concurrency:     3,
		Logger:          log.Noop,
	}
}

func entry(n, owner int, balance int64) Chequebook {
	return Chequebook{Owner: testAddress(owner), Address: testAddress(n), Balance: big.NewInt(balance)}
}

// describe makes results comparable: big.Int values that are equal can differ
// in their internal representation.
func describe(cs []Chequebook) []string {
	out := []string{}
	for _, c := range cs {
		out = append(out, fmt.Sprintf("%s %s %s", c.Owner, c.Address, c.Balance))
	}
	return out
}

func checkChequebooks(t *testing.T, got, want []Chequebook) {
	t.Helper()

	if g, w := describe(got), describe(want); !reflect.DeepEqual(g, w) {
		t.Errorf("got chequebooks\n%s\nwant\n%s", strings.Join(g, "\n"), strings.Join(w, "\n"))
	}
}

var fundedEntries = []Chequebook{entry(7, 998, 70), entry(4, 999, 40), entry(2, 1000, 20)}

func TestCollectFundedOnly(t *testing.T) {
	t.Parallel()

	r, err := Collect(context.Background(), newTestBackend(), testOptions())
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if r.Deployed != 7 || r.Funded != 3 || len(r.Unreadable) != 0 {
		t.Errorf("got deployed %d, funded %d, unreadable %v, want 7, 3, none", r.Deployed, r.Funded, r.Unreadable)
	}
	checkChequebooks(t, r.Chequebooks, fundedEntries)
}

func TestCollectIncludeEmpty(t *testing.T) {
	t.Parallel()

	o := testOptions()
	o.IncludeEmpty = true
	r, err := Collect(context.Background(), newTestBackend(), o)
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if r.Deployed != 7 || r.Funded != 3 {
		t.Errorf("got deployed %d, funded %d, want 7, 3", r.Deployed, r.Funded)
	}
	checkChequebooks(t, r.Chequebooks, []Chequebook{
		entry(6, 998, 0), entry(7, 998, 70),
		entry(3, 999, 0), entry(4, 999, 40), entry(5, 999, 0),
		entry(1, 1000, 0), entry(2, 1000, 20),
	})
}

func TestCollectReadsOwnersOfExportedOnly(t *testing.T) {
	t.Parallel()

	b := newTestBackend()
	if _, err := Collect(context.Background(), b, testOptions()); err != nil {
		t.Fatalf("Collect: %v", err)
	}

	slices.SortFunc(b.ownerReads, common.Address.Cmp)
	if want := []common.Address{testAddress(2), testAddress(4), testAddress(7)}; !slices.Equal(b.ownerReads, want) {
		t.Errorf("read owners of %v, want %v", b.ownerReads, want)
	}
}

func TestCollectSplitsRejectedBatch(t *testing.T) {
	t.Parallel()

	b := newTestBackend()
	b.callErr = func(_, batch int) error {
		if batch > 2 {
			return fakeRPCError{code: -32000, msg: "out of gas"}
		}
		return nil
	}
	o := testOptions()
	o.BatchSize = 8
	r, err := Collect(context.Background(), b, o)
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	checkChequebooks(t, r.Chequebooks, fundedEntries)
}

func TestCollectDoesNotSplitOnRateLimitCode(t *testing.T) {
	t.Parallel()

	b := newTestBackend()
	b.callErr = func(int, int) error { return fakeRPCError{code: -32005, msg: "limit exceeded"} }
	o := testOptions()
	o.BatchSize = 8
	_, err := Collect(context.Background(), b, o)
	if err == nil || strings.Contains(err.Error(), "historical state") {
		t.Errorf("got error %v, want one that does not blame missing state", err)
	}
	if b.calls != 1 {
		t.Errorf("made %d calls, want 1", b.calls)
	}
}

func TestCollectUnreadable(t *testing.T) {
	t.Parallel()

	b := newTestBackend()
	b.callResult = func(target common.Address, _ int) (callResult, bool) {
		switch target {
		case testAddress(4):
			return callResult{Success: false}, true
		case testAddress(1):
			return callResult{Success: true}, true
		}
		return callResult{}, false
	}
	r, err := Collect(context.Background(), b, testOptions())
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if want := []common.Address{testAddress(1), testAddress(4)}; !slices.Equal(r.Unreadable, want) {
		t.Errorf("got unreadable %v, want %v", r.Unreadable, want)
	}
	checkChequebooks(t, r.Chequebooks, []Chequebook{entry(7, 998, 70), entry(2, 1000, 20)})
}

func TestCollectRereadsFailedCall(t *testing.T) {
	t.Parallel()

	b := newTestBackend()
	b.callResult = func(target common.Address, batch int) (callResult, bool) {
		return callResult{}, target == testAddress(4) && batch > 1
	}
	r, err := Collect(context.Background(), b, testOptions())
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if len(r.Unreadable) != 0 {
		t.Errorf("got unreadable %v, want none", r.Unreadable)
	}
	checkChequebooks(t, r.Chequebooks, fundedEntries)
}

func TestCollectPinsBlock(t *testing.T) {
	t.Parallel()

	b := newTestBackend()
	if _, err := Collect(context.Background(), b, testOptions()); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if len(b.blocks) == 0 {
		t.Fatal("no contract reads recorded")
	}
	for _, block := range b.blocks {
		if block != testEndBlock {
			t.Errorf("read at block %d, want %d", block, testEndBlock)
		}
	}
}

func TestCollectMissingCode(t *testing.T) {
	t.Parallel()

	for name, address := range map[string]common.Address{
		"factory":    testFactory,
		"Multicall3": common.HexToAddress("0xcA11bde05977b3631167028862bE2a173976CA11"),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			b := newTestBackend()
			b.noCode = address
			_, err := Collect(context.Background(), b, testOptions())
			if err == nil || !strings.Contains(err.Error(), name) || !strings.Contains(err.Error(), "1000") {
				t.Errorf("got error %v, want one naming %s and block 1000", err, name)
			}
			if b.queries != 0 {
				t.Errorf("made %d log queries, want 0", b.queries)
			}
		})
	}
}

func TestCollectTransientErrorAborts(t *testing.T) {
	t.Parallel()

	for _, concurrency := range []int{1, 8} {
		t.Run(fmt.Sprint(concurrency), func(t *testing.T) {
			t.Parallel()

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			b := newTestBackend()
			b.callErr = func(n, _ int) error {
				if n == 3 {
					return rpc.HTTPError{StatusCode: 429, Status: "429 Too Many Requests"}
				}
				return nil
			}
			o := testOptions()
			o.Concurrency = concurrency
			r, err := Collect(ctx, b, o)
			var httpErr rpc.HTTPError
			if !errors.As(err, &httpErr) {
				t.Errorf("got error %v, want the http error", err)
			}
			if r != nil {
				t.Errorf("got a result %v next to the error", r)
			}
			if err != nil && strings.Contains(err.Error(), "historical state") {
				t.Errorf("rate limiting is reported as missing state: %v", err)
			}
		})
	}
}

func TestCollectCanceled(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	b := newTestBackend()
	b.callErr = func(int, int) error { cancel(); return nil }
	r, err := Collect(ctx, b, testOptions())
	if !errors.Is(err, context.Canceled) || r != nil {
		t.Errorf("got result %v and error %v, want none and context.Canceled", r, err)
	}
}

func TestCollectHistoricalStateError(t *testing.T) {
	t.Parallel()

	b := newTestBackend()
	b.callErr = func(int, int) error { return fakeRPCError{code: -32000, msg: "missing trie node"} }
	_, err := Collect(context.Background(), b, testOptions())
	if err == nil || !strings.Contains(err.Error(), "endpoint must serve historical state") {
		t.Errorf("got error %v, want the historical state hint", err)
	}
}

func TestCollectHistoricalStateErrorOnCodeCheck(t *testing.T) {
	t.Parallel()

	b := newTestBackend()
	b.codeErr = fakeRPCError{code: -32000, msg: "missing trie node"}
	_, err := Collect(context.Background(), b, testOptions())
	if err == nil || !strings.Contains(err.Error(), "endpoint must serve historical state") {
		t.Errorf("got error %v, want the historical state hint", err)
	}
}

func TestCollectDetectsMissingDeployments(t *testing.T) {
	t.Parallel()

	b := newTestBackend()
	b.hidden = 1
	r, err := Collect(context.Background(), b, testOptions())
	if err == nil || r != nil || !strings.Contains(err.Error(), "6") || !strings.Contains(err.Error(), "7") {
		t.Errorf("got result %v and error %v, want an error with both counts", r, err)
	}
}

func TestCollectFromLaterStart(t *testing.T) {
	t.Parallel()

	o := testOptions()
	o.StartBlock = 104 // the first three were deployed before
	r, err := Collect(context.Background(), newTestBackend(), o)
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if r.Deployed != 4 {
		t.Errorf("got deployed %d, want 4", r.Deployed)
	}
}
