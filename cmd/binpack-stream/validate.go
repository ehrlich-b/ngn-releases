package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"sync"

	"github.com/ehrlich-b/ngn/trainer/binpack"
)

type validationEntry struct {
	Path             string `json:"path"`
	SHA256           string `json:"sha256"`
	Decoded          uint64 `json:"decoded"`
	ValueNoneSkipped uint64 `json:"value_none_skipped"`
	MaxAbsRaw        int    `json:"max_abs_raw"`
	Valid            bool   `json:"valid"`
}

func validate(args []string, output io.Writer) error {
	if len(args) != 1 || !(strings.HasSuffix(args[0], ".binpack") || strings.HasSuffix(args[0], ".binpack.zst")) {
		return fmt.Errorf("usage: binpack-stream validate FILE.binpack[.zst]")
	}
	entry := validationEntry{Path: args[0]}
	scanErr := entry.scan()
	entry.Valid = scanErr == nil
	writeErr := json.NewEncoder(output).Encode(entry)
	if scanErr != nil {
		return scanErr
	}
	return writeErr
}

func (entry *validationEntry) scan() error {
	file, err := os.Open(entry.Path)
	if err != nil {
		return err
	}
	defer file.Close()
	before, err := file.Stat()
	if err != nil {
		return err
	}
	digest := sha256.New()
	input := io.TeeReader(file, digest)
	ctx, cancel := context.WithCancel(context.Background())
	src := source{path: entry.Path}
	defer func() {
		cancel()
		_ = src.close()
	}()
	if err := src.open(ctx, input); err != nil {
		return fmt.Errorf("%s: %w", entry.Path, err)
	}
	if err := entry.scanChunks(src.reader); err != nil {
		return fmt.Errorf("%s: %w", entry.Path, err)
	}
	if err := src.close(); err != nil {
		return fmt.Errorf("%s: %w", entry.Path, err)
	}
	after, err := os.Stat(entry.Path)
	if err != nil {
		return err
	}
	if !os.SameFile(before, after) || before.Size() != after.Size() || before.ModTime() != after.ModTime() {
		return fmt.Errorf("%s: file changed during validation", entry.Path)
	}
	entry.SHA256 = hex.EncodeToString(digest.Sum(nil))
	if entry.Decoded == 0 {
		return fmt.Errorf("%s: empty binpack", entry.Path)
	}
	if entry.MaxAbsRaw > binpack.ProducerMaxScore {
		return fmt.Errorf("%s: max |raw| %d exceeds producer range %d", entry.Path, entry.MaxAbsRaw, binpack.ProducerMaxScore)
	}
	return nil
}

func (entry *validationEntry) scanChunks(reader io.Reader) error {
	type chunkResult struct {
		decoded, skipped uint64
		maxAbs           int
		err              error
	}
	results := make([]chunkResult, min(2, runtime.GOMAXPROCS(0)))
	var offset int64
	for {
		var wg sync.WaitGroup
		var readErr error
		n := 0
		for i := range results {
			chunk, err := binpack.ReadChunk(reader, offset)
			if err != nil {
				readErr = err
				break
			}
			result := &results[i]
			*result = chunkResult{}
			n++
			wg.Add(1)
			go func(at int64) {
				defer wg.Done()
				result.err = binpack.DecodeChunk(chunk, at, func(e binpack.Entry) error {
					result.decoded++
					if e.Score == valueNone {
						result.skipped++
					} else {
						raw := int(e.Score)
						result.maxAbs = max(result.maxAbs, raw, -raw)
					}
					return nil
				})
			}(offset)
			offset += 8 + int64(len(chunk))
		}
		wg.Wait()
		for _, result := range results[:n] {
			entry.Decoded += result.decoded
			entry.ValueNoneSkipped += result.skipped
			entry.MaxAbsRaw = max(entry.MaxAbsRaw, result.maxAbs)
			if result.err != nil {
				return result.err
			}
		}
		if readErr == io.EOF {
			return nil
		}
		if readErr != nil {
			return readErr
		}
	}
}
