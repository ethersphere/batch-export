package chequebook

import (
	"bufio"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/ethereum/go-ethereum/common"
)

// Metadata describes what an export covers.
type Metadata struct {
	ChainID       int64
	Factory       common.Address
	StartBlock    uint64
	EndBlock      uint64
	IncludesEmpty bool
}

// File is an export being written. It becomes visible at its final path only
// when it is complete.
type File struct {
	plain *tempFile
	gzip  *tempFile // nil without compression
}

// CreateFile opens a temporary file next to path, so an unusable destination
// fails before the export starts. With compress, a GZIP copy is written to path
// with the .gzip extension added. The caller must close the file.
func CreateFile(path string, compress bool) (*File, error) {
	plain, err := createTemp(path)
	if err != nil {
		return nil, err
	}

	f := &File{plain: plain}
	if compress {
		f.gzip, err = createTemp(path + ".gzip")
		if err != nil {
			return nil, errors.Join(err, f.Close())
		}
	}
	return f, nil
}

// Commit writes the export and moves it to its final path, replacing any file
// there. It returns the size of the file and the size it has with gzip, which
// is measured even without compression.
func (f *File) Commit(m Metadata, r *Result) (size, gzipSize int64, err error) {
	var plainSize, compressedSize countingWriter
	compressed := io.Writer(&compressedSize)
	if f.gzip != nil {
		compressed = io.MultiWriter(f.gzip, &compressedSize)
	}
	buffered := bufio.NewWriter(f.plain)
	gzipWriter := gzip.NewWriter(compressed)

	if err := write(io.MultiWriter(buffered, &plainSize, gzipWriter), m, r); err != nil {
		return 0, 0, fmt.Errorf("failed to write export: %w", err)
	}
	if err := errors.Join(buffered.Flush(), gzipWriter.Close()); err != nil {
		return 0, 0, fmt.Errorf("failed to write export: %w", err)
	}

	// Nothing is moved before every file is complete.
	files := []*tempFile{f.plain}
	if f.gzip != nil {
		files = append(files, f.gzip)
	}
	for _, t := range files {
		if err := t.finish(); err != nil {
			return 0, 0, err
		}
	}
	for _, t := range files {
		if err := t.move(); err != nil {
			return 0, 0, err
		}
	}

	return int64(plainSize), int64(compressedSize), nil
}

// Close removes the temporary files unless the export was committed.
func (f *File) Close() error {
	err := f.plain.discard()
	if f.gzip != nil {
		err = errors.Join(err, f.gzip.discard())
	}
	return err
}

// tempFile is written next to its final path and moved there when complete.
type tempFile struct {
	*os.File
	path  string
	moved bool
}

func createTemp(path string) (*tempFile, error) {
	if path == "" {
		return nil, errors.New("the output file path is empty")
	}
	if info, err := os.Stat(path); err == nil && info.IsDir() {
		return nil, fmt.Errorf("output file %q is a directory", path)
	}

	file, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp-*")
	if err != nil {
		return nil, fmt.Errorf("failed to create temporary output file: %w", err)
	}
	return &tempFile{File: file, path: path}, nil
}

func (t *tempFile) finish() error {
	// Temporary files are created readable by their owner only.
	if err := t.Chmod(0o644); err != nil {
		return fmt.Errorf("failed to set output file mode: %w", err)
	}
	if err := t.Close(); err != nil {
		return fmt.Errorf("failed to close output file: %w", err)
	}
	return nil
}

func (t *tempFile) move() error {
	if err := os.Rename(t.Name(), t.path); err != nil {
		return fmt.Errorf("failed to move output file in place: %w", err)
	}
	t.moved = true
	return nil
}

func (t *tempFile) discard() error {
	if t.moved {
		return nil
	}
	// Already closed if the export failed late; only the removal matters.
	_ = t.Close()
	return os.Remove(t.Name())
}

// write encodes the export as one JSON object with one chequebook per line.
func write(w io.Writer, m Metadata, r *Result) error {
	unreadable := r.Unreadable
	if unreadable == nil {
		unreadable = []common.Address{}
	}
	unreadableJSON, err := json.MarshalIndent(unreadable, "  ", "  ")
	if err != nil {
		return err
	}

	if _, err := fmt.Fprintf(w, `{
  "chainId": %d,
  "factory": "%#x",
  "startBlock": %d,
  "endBlock": %d,
  "deployed": %d,
  "includesEmpty": %t,
  "unreadable": %s,
  "chequebooks": [`, m.ChainID, m.Factory, m.StartBlock, m.EndBlock, r.Deployed, m.IncludesEmpty, unreadableJSON); err != nil {
		return err
	}

	separator := "\n"
	for _, c := range r.Chequebooks {
		if _, err := fmt.Fprintf(w, `%s    {"owner": "%#x", "chequebook": "%#x", "balance": "%s"}`, separator, c.Owner, c.Address, c.Balance); err != nil {
			return err
		}
		separator = ",\n"
	}
	end := "]\n}\n"
	if len(r.Chequebooks) > 0 {
		end = "\n  " + end
	}
	_, err = io.WriteString(w, end)
	return err
}

// countingWriter counts the bytes written to it.
type countingWriter int64

func (c *countingWriter) Write(p []byte) (int, error) {
	*c += countingWriter(len(p))
	return len(p), nil
}
