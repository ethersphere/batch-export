package chequebook

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"math/big"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/ethereum/go-ethereum/common"
)

var testMetadata = Metadata{
	ChainID:    100,
	Factory:    testFactory,
	StartBlock: 16515646,
	EndBlock:   50057591,
}

func testResult() *Result {
	huge, _ := new(big.Int).SetString("123456789012345678901234567890", 10)
	return &Result{
		Deployed: 5,
		Funded:   2,
		Chequebooks: []Chequebook{
			{Owner: common.HexToAddress("0xAB"), Address: common.HexToAddress("0xCD"), Balance: big.NewInt(10)},
			{Owner: common.HexToAddress("0xAB"), Address: common.HexToAddress("0xEF"), Balance: huge},
		},
		Unreadable: []common.Address{common.HexToAddress("0x01")},
	}
}

// commit writes the result to a new file and returns its content and sizes.
func commit(t *testing.T, r *Result) (content []byte, size, gzipSize int64) {
	t.Helper()

	path := filepath.Join(t.TempDir(), "out.json")
	f, err := CreateFile(path, false)
	if err != nil {
		t.Fatalf("CreateFile: %v", err)
	}
	size, gzipSize, err = f.Commit(testMetadata, r)
	if err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	content, err = os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	return content, size, gzipSize
}

func TestCommitFormat(t *testing.T) {
	t.Parallel()

	got, _, _ := commit(t, testResult())
	want := `{
  "chainId": 100,
  "factory": "0xc2d5a532cf69aa9a1378737d8ccdef884b6e7420",
  "startBlock": 16515646,
  "endBlock": 50057591,
  "deployed": 5,
  "includesEmpty": false,
  "unreadable": [
    "0x0000000000000000000000000000000000000001"
  ],
  "chequebooks": [
    {"owner": "0x00000000000000000000000000000000000000ab", "chequebook": "0x00000000000000000000000000000000000000cd", "balance": "10"},
    {"owner": "0x00000000000000000000000000000000000000ab", "chequebook": "0x00000000000000000000000000000000000000ef", "balance": "123456789012345678901234567890"}
  ]
}
`
	if string(got) != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	if !json.Valid(got) {
		t.Error("the file is not valid JSON")
	}
}

func TestCommitEmpty(t *testing.T) {
	t.Parallel()

	got, _, _ := commit(t, &Result{})
	if !json.Valid(got) {
		t.Fatalf("the file is not valid JSON:\n%s", got)
	}
	for _, want := range []string{`"unreadable": []`, `"chequebooks": []`} {
		if !bytes.Contains(got, []byte(want)) {
			t.Errorf("the file does not contain %s:\n%s", want, got)
		}
	}
}

func TestCommitSizes(t *testing.T) {
	t.Parallel()

	content, size, gzipSize := commit(t, testResult())
	if size != int64(len(content)) {
		t.Errorf("got size %d, want %d", size, len(content))
	}

	var compressed bytes.Buffer
	w := gzip.NewWriter(&compressed)
	if _, err := w.Write(content); err != nil {
		t.Fatalf("gzip write: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	if gzipSize != int64(compressed.Len()) {
		t.Errorf("got gzip size %d, want %d", gzipSize, compressed.Len())
	}
}

func TestCreateFileMissingDirectory(t *testing.T) {
	t.Parallel()

	if _, err := CreateFile(filepath.Join(t.TempDir(), "missing", "out.json"), false); err == nil {
		t.Error("got no error for a missing directory")
	}
}

func TestCreateFileRejectsDirectory(t *testing.T) {
	t.Parallel()

	if _, err := CreateFile(t.TempDir(), false); err == nil {
		t.Error("got no error for a path that is a directory")
	}
}

func TestCloseWithoutCommitKeepsExistingFile(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "out.json")
	if err := os.WriteFile(path, []byte("old"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	f, err := CreateFile(path, false)
	if err != nil {
		t.Fatalf("CreateFile: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	got, err := os.ReadFile(path)
	if err != nil || string(got) != "old" {
		t.Errorf("got content %q and error %v, want the old content", got, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Errorf("got directory %v and error %v, want only the old file", entries, err)
	}
}

func TestCreateFileRejectsEmptyPath(t *testing.T) {
	t.Parallel()

	f, err := CreateFile("", false)
	if err == nil {
		f.Close()
		t.Error("got no error for an empty path")
	}
}

func TestCreateFileRejectsUnusableGzipPath(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "out.json")
	if err := os.Mkdir(path+".gzip", 0o755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	f, err := CreateFile(path, true)
	if err == nil {
		f.Close()
		t.Error("got no error for a gzip path that is a directory")
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
		t.Errorf("got directory %v and error %v, want no temporary file", entries, err)
	}
}

func TestCommitCompressed(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "out.json")
	f, err := CreateFile(path, true)
	if err != nil {
		t.Fatalf("CreateFile: %v", err)
	}
	if _, _, err := f.Commit(testMetadata, testResult()); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	for _, name := range []string{path, path + ".gzip"} {
		info, err := os.Stat(name)
		if err != nil {
			t.Fatalf("Stat: %v", err)
		}
		// Windows has no such permission bits.
		if runtime.GOOS != "windows" && info.Mode().Perm() != 0o644 {
			t.Errorf("%s has mode %v, want 0644", name, info.Mode().Perm())
		}
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 2 {
		t.Errorf("got directory %v and error %v, want the two files", entries, err)
	}
}
