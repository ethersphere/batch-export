package cmd

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
)

const testMulticallABI = `[{"name":"aggregate3","type":"function","stateMutability":"payable",
	"inputs":[{"name":"calls","type":"tuple[]","components":[{"name":"target","type":"address"},{"name":"allowFailure","type":"bool"},{"name":"callData","type":"bytes"}]}],
	"outputs":[{"name":"returnData","type":"tuple[]","components":[{"name":"success","type":"bool"},{"name":"returnData","type":"bytes"}]}]}]`

type testCall struct {
	Target       common.Address
	AllowFailure bool
	CallData     []byte
}

type testCallResult struct {
	Success    bool
	ReturnData []byte
}

// chequebookRPC serves a chain with latest block 300 and finalized block 200.
// Chequebooks 0x1 and 0x3 belong to owner 0xaa and hold 1 and 0.5 tokens,
// chequebook 0x2 is empty.
func chequebookRPC(t *testing.T, chainID int64, requests *atomic.Int32) *httptest.Server {
	t.Helper()

	multicall, err := abi.JSON(strings.NewReader(testMulticallABI))
	if err != nil {
		t.Fatalf("parse abi: %v", err)
	}
	balances := map[common.Address]*big.Int{
		common.HexToAddress("0x1"): big.NewInt(10_000_000_000_000_000),
		common.HexToAddress("0x2"): new(big.Int),
		common.HexToAddress("0x3"): big.NewInt(5_000_000_000_000_000),
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)

		var req struct {
			ID     json.RawMessage   `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
			return
		}

		var result any
		switch req.Method {
		case "eth_chainId":
			result = hexutil.Uint64(chainID)
		case "eth_getBlockByNumber":
			number := int64(300)
			if string(req.Params[0]) == `"finalized"` {
				number = 200
			}
			result = &types.Header{Number: big.NewInt(number), Difficulty: new(big.Int)}
		case "eth_getTransactionCount":
			result = hexutil.Uint64(5) // 2 after creation, plus 3 deployments
		case "eth_getCode":
			result = hexutil.Bytes{0x60}
		case "eth_getLogs":
			logs := []types.Log{}
			for i := range 3 {
				logs = append(logs, types.Log{
					Topics:      []common.Hash{common.HexToHash("0xc0ffc525a1c7689549d7f79b49eca900e61ac49b43d977f680bcc3b36224c004")},
					Data:        common.BigToHash(big.NewInt(int64(i + 1))).Bytes(),
					BlockNumber: uint64(110 + i),
				})
			}
			result = logs
		case "eth_call":
			var msg struct {
				Input hexutil.Bytes `json:"input"`
			}
			if err := json.Unmarshal(req.Params[0], &msg); err != nil {
				t.Errorf("decode call: %v", err)
				return
			}
			args, err := multicall.Methods["aggregate3"].Inputs.Unpack(msg.Input[4:])
			if err != nil {
				t.Errorf("unpack call: %v", err)
				return
			}
			var results []testCallResult
			for _, c := range *abi.ConvertType(args[0], new([]testCall)).(*[]testCall) {
				value := common.BigToHash(balances[c.Target])
				if hexutil.Encode(c.CallData) == "0x1d143848" { // issuer()
					value = common.HexToHash("0xaa")
				}
				results = append(results, testCallResult{Success: true, ReturnData: value.Bytes()})
			}
			output, err := multicall.Methods["aggregate3"].Outputs.Pack(results)
			if err != nil {
				t.Errorf("pack result: %v", err)
				return
			}
			result = hexutil.Bytes(output)
		default:
			t.Errorf("unexpected rpc method %q", req.Method)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result}); err != nil {
			t.Errorf("encode response: %v", err)
		}
	}))
	t.Cleanup(server.Close)

	return server
}

// runExportChequebooks runs the command and returns what it printed.
func runExportChequebooks(t *testing.T, args ...string) (string, error) {
	t.Helper()

	c, err := newCommand()
	if err != nil {
		t.Fatalf("newCommand: %v", err)
	}
	var out bytes.Buffer
	c.root.SetOut(&out)
	c.root.SetArgs(append([]string{"export-chequebooks", "--verbosity", "silent"}, args...))
	err = c.Execute(context.Background())
	return out.String(), err
}

type exportedFile struct {
	StartBlock  uint64 `json:"startBlock"`
	EndBlock    uint64 `json:"endBlock"`
	Deployed    int    `json:"deployed"`
	Chequebooks []struct {
		Owner      string `json:"owner"`
		Chequebook string `json:"chequebook"`
		Balance    string `json:"balance"`
	} `json:"chequebooks"`
}

func readExport(t *testing.T, path string) (exportedFile, []byte) {
	t.Helper()

	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	var f exportedFile
	if err := json.Unmarshal(content, &f); err != nil {
		t.Fatalf("decode export: %v", err)
	}
	return f, content
}

func TestExportChequebooks(t *testing.T) {
	t.Parallel()

	server := chequebookRPC(t, 100, new(atomic.Int32))
	path := filepath.Join(t.TempDir(), "out.json")
	out, err := runExportChequebooks(t, "--endpoint", server.URL, "--start", "100", "--output", path, "--compress")
	if err != nil {
		t.Fatalf("export: %v", err)
	}

	f, content := readExport(t, path)
	if f.StartBlock != 100 || f.EndBlock != 200 || f.Deployed != 3 {
		t.Errorf("got start %d, end %d, deployed %d, want 100, 200 (finalized), 3", f.StartBlock, f.EndBlock, f.Deployed)
	}
	if len(f.Chequebooks) != 2 || f.Chequebooks[0].Balance != "10000000000000000" || f.Chequebooks[1].Balance != "5000000000000000" {
		t.Errorf("got chequebooks %+v, want the two with funds", f.Chequebooks)
	}

	file, err := os.Open(path + ".gzip")
	if err != nil {
		t.Fatalf("open gzip: %v", err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		t.Fatalf("stat gzip: %v", err)
	}
	r, err := gzip.NewReader(file)
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	if got, err := io.ReadAll(r); err != nil || !bytes.Equal(got, content) {
		t.Errorf("the gzip file does not hold the export (error %v)", err)
	}

	want := fmt.Sprintf(`Chequebooks deployed:   3
Chequebooks with funds: 2
Chequebooks exported:   2
Chequebooks unreadable: 0
Owners (exported):      1
  with more than one:   1
Total balance:          1.5 xBZZ
Last block:             200
File:                   %s
File size:              %d bytes
Gzip size:              %d bytes
`, path, len(content), info.Size())
	if out != want {
		t.Errorf("got summary\n%s\nwant\n%s", out, want)
	}
}

func TestExportChequebooksIncludeEmpty(t *testing.T) {
	t.Parallel()

	server := chequebookRPC(t, 100, new(atomic.Int32))
	path := filepath.Join(t.TempDir(), "out.json")
	if _, err := runExportChequebooks(t, "--endpoint", server.URL, "--start", "100", "--output", path, "--include-empty"); err != nil {
		t.Fatalf("export: %v", err)
	}
	if f, _ := readExport(t, path); len(f.Chequebooks) != 3 {
		t.Errorf("got %d chequebooks, want 3", len(f.Chequebooks))
	}
}

func TestExportChequebooksFlagDefaults(t *testing.T) {
	t.Parallel()

	c, err := newCommand()
	if err != nil {
		t.Fatalf("newCommand: %v", err)
	}
	cmd, _, err := c.root.Find([]string{"export-chequebooks"})
	if err != nil {
		t.Fatalf("Find: %v", err)
	}
	for name, want := range map[string]string{
		"batch-size":        "500",
		"block-range-limit": "250000",
		"compress":          "false",
		"concurrency":       "4",
		"end":               "0",
		"endpoint":          "https://rpc.gnosischain.com",
		"include-empty":     "false",
		"max-request":       "15",
		"output":            "chequebooks.json",
		"retry-delay":       "1s",
		"retry-max":         "8",
		"start":             "0",
	} {
		flag := cmd.Flags().Lookup(name)
		if flag == nil {
			t.Errorf("flag --%s is missing", name)
		} else if flag.DefValue != want {
			t.Errorf("--%s defaults to %s, want %s", name, flag.DefValue, want)
		}
	}
}

func TestExportChequebooksInvalidFlags(t *testing.T) {
	t.Parallel()

	for name, value := range map[string]string{
		"batch-size":        "0",
		"block-range-limit": "0",
		"concurrency":       "0",
		"max-request":       "0",
		"retry-delay":       "0s",
		"retry-max":         "-1",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			var requests atomic.Int32
			server := chequebookRPC(t, 100, &requests)
			path := filepath.Join(t.TempDir(), "out.json")
			_, err := runExportChequebooks(t, "--endpoint", server.URL, "--start", "100", "--output", path, "--"+name+"="+value)
			if err == nil || !strings.Contains(err.Error(), "--"+name) {
				t.Errorf("got error %v, want one naming --%s", err, name)
			}
			if n := requests.Load(); n != 0 {
				t.Errorf("made %d requests, want 0", n)
			}
		})
	}
}

func TestExportChequebooksBlockRange(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		chainID int64
		args    []string
		want    []string
	}{
		{name: "start after end", chainID: 100, args: []string{"--start=150", "--end=120"}, want: []string{"150", "120"}},
		{name: "default start after end", chainID: 100, want: []string{"16515646", "200"}},
		{name: "end not finalized", chainID: 100, args: []string{"--start=100", "--end=250"}, want: []string{"--end 250", "200"}},
		{name: "start required", chainID: 11155111, want: []string{"--start", "11155111"}},
		{name: "unknown chain", chainID: 5, args: []string{"--start", "100"}, want: []string{"chain ID 5"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			server := chequebookRPC(t, tt.chainID, new(atomic.Int32))
			dir := t.TempDir()
			_, err := runExportChequebooks(t, append([]string{"--endpoint", server.URL, "--output", filepath.Join(dir, "out.json")}, tt.args...)...)
			if err == nil {
				t.Fatal("got no error")
			}
			for _, want := range tt.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not contain %q", err, want)
				}
			}
			checkEmptyDir(t, dir)
		})
	}
}

func TestExportChequebooksFailureLeavesNoFile(t *testing.T) {
	t.Parallel()

	backend := chequebookRPC(t, 100, new(atomic.Int32))
	// Everything works until the contracts are read.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request: %v", err)
			return
		}
		if bytes.Contains(body, []byte(`"eth_call"`)) {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		backend.Config.Handler.ServeHTTP(w, r)
	}))
	defer server.Close()

	dir := t.TempDir()
	out, err := runExportChequebooks(t, "--endpoint", server.URL, "--start", "100", "--output", filepath.Join(dir, "out.json"), "--retry-max", "1", "--retry-delay", "1ms")
	if err == nil || !strings.Contains(err.Error(), "429") {
		t.Errorf("got error %v, want the rate limit error", err)
	}
	if out != "" {
		t.Errorf("printed %q for a failed export", out)
	}
	checkEmptyDir(t, dir)
}

func checkEmptyDir(t *testing.T, dir string) {
	t.Helper()

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("the output directory holds %v, want nothing", entries)
	}
}

func TestFormatTokens(t *testing.T) {
	t.Parallel()

	for amount, want := range map[int64]string{
		0:                      "0",
		1:                      "0.0000000000000001",
		15_000_000_000_000_000: "1.5",
		20_000_000_000_000_000: "2",
	} {
		if got := formatTokens(big.NewInt(amount)); got != want {
			t.Errorf("formatTokens(%d) = %s, want %s", amount, got, want)
		}
	}
}

// TestExportChequebooksLimits checks that the limit flags reach the requests.
func TestExportChequebooksLimits(t *testing.T) {
	t.Parallel()

	backend := chequebookRPC(t, 100, new(atomic.Int32))
	var logQueries, balanceReads atomic.Int32
	both := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request: %v", err)
			return
		}
		switch {
		case bytes.Contains(body, []byte(`"eth_getLogs"`)):
			if logQueries.Add(1) > 1 {
				// The backend ignores the range, so only the first query is
				// answered with the deployments.
				fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":[]}`)
				return
			}
		case bytes.Contains(body, []byte("b7ec1a33")): // liquidBalance()
			// Two calls of one chequebook each must be in flight together.
			if balanceReads.Add(1) == 2 {
				close(both)
			}
			select {
			case <-both:
			case <-time.After(5 * time.Second):
				t.Error("contract reads do not run concurrently")
			}
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		backend.Config.Handler.ServeHTTP(w, r)
	}))
	defer server.Close()

	path := filepath.Join(t.TempDir(), "out.json")
	if _, err := runExportChequebooks(t, "--endpoint", server.URL, "--start=101", "--output", path,
		"--block-range-limit=50", "--batch-size=1", "--concurrency=2"); err != nil {
		t.Fatalf("export: %v", err)
	}
	if n := logQueries.Load(); n != 2 {
		t.Errorf("made %d log queries for 100 blocks, want 2", n)
	}
	if n := balanceReads.Load(); n != 3 {
		t.Errorf("made %d balance reads for 3 chequebooks, want 3", n)
	}
}

func TestExportChequebooksRateLimit(t *testing.T) {
	t.Parallel()

	var requests atomic.Int32
	server := chequebookRPC(t, 100, &requests)
	started := time.Now()
	if _, err := runExportChequebooks(t, "--endpoint", server.URL, "--start", "100",
		"--output", filepath.Join(t.TempDir(), "out.json"), "--max-request=5"); err != nil {
		t.Fatalf("export: %v", err)
	}
	// The first five requests pass at once, the others wait 200 ms each.
	if want := time.Duration(requests.Load()-5) * 200 * time.Millisecond * 9 / 10; want <= 0 || time.Since(started) < want {
		t.Errorf("%d requests took %s, want at least %s", requests.Load(), time.Since(started), want)
	}
}
