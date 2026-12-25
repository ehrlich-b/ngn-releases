package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"math/rand"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/ehrlich-b/ngn/trainer/binpack"
)

type source struct {
	path       string
	scale      float64
	postFactor float64
	tagNew     bool
	index      uint16
	januaryQ   bool
	identity   *[32]byte
	offset     int64
	chains     uint64
	reader     io.ReadCloser
	zstd       *exec.Cmd
}

func (s *source) open(ctx context.Context, input io.Reader) (err error) {
	if strings.HasSuffix(s.path, ".zst") {
		args := []string{"-dc"}
		if input == nil {
			args = append(args, "--", s.path)
		}
		s.zstd = exec.CommandContext(ctx, "/usr/bin/zstd", args...)
		s.zstd.Stdin = input
		s.zstd.Stderr = os.Stderr
		s.reader, err = s.zstd.StdoutPipe()
		if err == nil {
			err = s.zstd.Start()
		}
		return err
	}
	if input != nil {
		s.reader = io.NopCloser(input)
	} else {
		s.reader, err = os.Open(s.path)
	}
	return err
}

func (s *source) close() error {
	if s.reader == nil {
		return nil
	}
	err := s.reader.Close()
	s.reader = nil
	if s.zstd != nil && s.zstd.Process != nil {
		return s.zstd.Wait()
	}
	return err
}

type candidate struct {
	row         record
	raw         int16
	start, keep bool
}

type chunkPage struct {
	rows []candidate
	err  error
}

type chunkStream struct {
	source *source
	pages  <-chan chunkPage
}

func startChunk(ctx context.Context, wg *sync.WaitGroup, src *source, offset int64, data []byte, c converter) chunkStream {
	pages := make(chan chunkPage)
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(pages)
		send := func(page chunkPage) error {
			select {
			case pages <- page:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		batch := make([]candidate, 0, 4096)
		err := binpack.DecodeChunk(data, offset, func(e binpack.Entry) error {
			row, keep, err := c.convert(e, src.scale, src.postFactor, src.januaryQ)
			if err != nil {
				return err
			}
			if src.tagNew {
				row[29] = 1 // Internal source marker in the first archive padding byte.
			}
			if src.index != 0 {
				binary.LittleEndian.PutUint16(row[30:32], src.index)
			}
			batch = append(batch, candidate{row, e.Score, e.Index == 0, keep})
			if len(batch) == cap(batch) {
				err = send(chunkPage{rows: batch})
				batch = make([]candidate, 0, 4096)
			}
			return err
		})
		if ctx.Err() == nil {
			_ = send(chunkPage{rows: batch, err: err})
		}
	}()
	return chunkStream{src, pages}
}

type stream struct {
	output           *bufio.Writer
	rng              *rand.Rand
	buffer           []record
	capacity         int
	keep             float64
	limit            uint64
	outputClosed     bool
	prefix           uint64
	Eligible         uint64         `json:"eligible,omitempty"`
	Decoded          uint64         `json:"decoded"`
	Emitted          uint64         `json:"emitted"`
	ValueNoneSkipped uint64         `json:"value_none_skipped"`
	MaxAbsRaw        int            `json:"max_abs_raw"`
	DecodeErrors     int            `json:"decode_errors"`
	Histogram        map[int]uint64 `json:"raw_score_histogram_width_100,omitempty"`
}

func (s *stream) write(row record) error {
	if _, err := s.output.Write(row[:]); err != nil {
		return err
	}
	s.Emitted++
	return nil
}

func (s *stream) take(row record) error {
	if s.keep < 1 && s.rng.Float64() >= s.keep {
		return nil
	}
	if s.capacity == 0 {
		return s.write(row)
	}
	if len(s.buffer) < s.capacity {
		s.buffer = append(s.buffer, row)
		return nil
	}
	i := s.rng.Intn(len(s.buffer))
	old := s.buffer[i]
	s.buffer[i] = row
	return s.write(old)
}

// group decodes at most workers independent chunks concurrently. The queue
// orders completed pages by file round and byte offset, irrespective of timing.
func (s *stream) group(files []*source, workers int, c converter) error {
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	defer func() {
		cancel()
		wg.Wait()
		for _, src := range files {
			// Kill an unfinished decompressor before closing its pipe.
			if src.reader != nil && src.zstd != nil && src.zstd.Process != nil {
				_ = src.zstd.Process.Kill()
			}
			_ = src.close()
		}
	}()
	active := append([]*source(nil), files...)
	for _, src := range active {
		if err := src.open(ctx, nil); err != nil {
			return fmt.Errorf("%s: %w", src.path, err)
		}
	}
	var pending []chunkStream
	stopped := false
	for len(active) != 0 || len(pending) != 0 {
		for !stopped && len(active) != 0 && len(pending) < workers {
			src := active[0]
			active = active[1:]
			offset := src.offset
			data, err := binpack.ReadChunk(src.reader, offset)
			if err == io.EOF {
				err = src.close()
				if err == nil {
					continue
				}
			}
			// Report read failures after preceding chunks, in input order.
			if err != nil {
				pages := make(chan chunkPage, 1)
				pages <- chunkPage{err: err}
				close(pages)
				pending = append(pending, chunkStream{src, pages})
				continue
			}
			src.offset += int64(8 + len(data))
			sourceConverter := c
			if src.identity == nil {
				sourceConverter.conflicts = nil
			}
			pending = append(pending, startChunk(ctx, &wg, src, offset, data, sourceConverter))
			active = append(active, src)
		}
		if len(pending) == 0 {
			break
		}
		work := pending[0]
		pending = pending[1:]
		legacyKeep := true
		for page := range work.pages {
			for _, entry := range page.rows {
				s.Decoded++
				if entry.raw == valueNone {
					s.ValueNoneSkipped++
				} else {
					raw := int(entry.raw)
					s.MaxAbsRaw = max(s.MaxAbsRaw, raw, -raw)
				}
				if s.Histogram != nil {
					s.Histogram[int(math.Floor(float64(entry.raw)/100))*100]++
				}
				if stopped {
					continue
				}
				if entry.start {
					if work.source.identity != nil {
						legacyKeep = legacyTrain(*work.source.identity, work.source.chains)
					}
					work.source.chains++
				}
				if legacyKeep && entry.keep {
					s.Eligible++
					if err := s.take(entry.row); err != nil {
						if !errors.Is(err, syscall.EPIPE) {
							return err
						}
						s.outputClosed = true
					}
					// Drain results from in-flight chunks so early closure cannot hide a decoder error.
					stopped = s.outputClosed || (s.prefix != 0 && s.Eligible == s.prefix)
				}
				if s.limit != 0 && s.Decoded == s.limit {
					return nil
				}
			}
			if page.err != nil {
				return fmt.Errorf("%s: %w", work.source.path, page.err)
			}
		}
	}
	return nil
}

func fileOptions(flags *flag.FlagSet, name, usage string) map[string]string {
	options := make(map[string]string)
	flags.Func(name, usage, func(arg string) error {
		i := strings.LastIndexByte(arg, '=')
		if i <= 0 || i == len(arg)-1 {
			return fmt.Errorf("expected FILE=VALUE")
		}
		path := arg[:i]
		if _, set := options[path]; set {
			return fmt.Errorf("option repeated for %s", path)
		}
		options[path] = arg[i+1:]
		return nil
	})
	return options
}

func run(args []string, output, report io.Writer) error {
	if len(args) > 0 && args[0] == "validate" {
		return validate(args[1:], output)
	}
	flags := flag.NewFlagSet("binpack-stream", flag.ContinueOnError)
	flags.SetOutput(report)
	keep := flags.Float64("keep", 1, "probability of retaining an eligible position")
	seed := flags.Int64("seed", 1, "skip and shuffle seed")
	shuffle := flags.Int("shuffle-records", 0, "number of records in the shuffle buffer (zero preserves order)")
	workers := flags.Int("workers", min(2, runtime.GOMAXPROCS(0)), "number of parallel BINP chunk decoders")
	limit := flags.Uint64("limit", 0, "stop after this many decoded positions (zero reads all)")
	prefix := flags.Uint64("eligible-prefix", 0, "use this many eligible records before shuffle or sampling")
	januaryQ := flags.Bool("january-q", false, "use January producer Q targets in the selected prefix")
	conflicts := flags.String("conflicts", "", "K4 conflicts.bin exclusion ledger for sources with --source-sha256")
	tagNew := flags.Bool("tag-new-sources", false, "mark non-legacy rows in the first archive padding byte")
	tagSources := flags.Bool("tag-source-index", false, "write a one-based input index in the last two padding bytes")
	histogram := flags.Bool("histogram", false, "report the decoded raw score histogram")
	scales := fileOptions(flags, "scale", "per-file raw score scale, FILE=FACTOR (default 1)")
	postFactors := fileOptions(flags, "post-factor", "multiply eligible mapped scores by FILE=FACTOR (default 1, saturates at int16 limits)")
	identities := fileOptions(flags, "source-sha256", "original uncompressed FILE=SHA256 for the legacy K4 chain split")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() == 0 || !(*keep > 0 && *keep <= 1) || *shuffle < 0 || *workers < 1 || *workers > 64 {
		return fmt.Errorf("provide binpacks, keep in (0,1], a nonnegative shuffle size and 1..64 workers")
	}

	if *prefix != 0 && (flags.NArg() != 1 || *limit != 0) {
		return fmt.Errorf("--eligible-prefix needs exactly one file and no --limit")
	}

	if *tagSources && (flags.NArg() > 65535 || *januaryQ) {
		return fmt.Errorf("--tag-source-index supports up to 65535 files and no January Q tags")
	}

	if *januaryQ && len(postFactors) != 0 {
		return fmt.Errorf("--post-factor cannot be used with --january-q")
	}
	if *januaryQ && (*prefix == 0 || *tagNew || len(scales) != 0 || len(identities) != 0 || *conflicts != "") {
		return fmt.Errorf("--january-q requires a new eligible prefix without raw score scaling")
	}

	var sources []*source
	factored := make(map[string]bool)
	for index, path := range flags.Args() {
		if !strings.HasSuffix(path, ".binpack") && !strings.HasSuffix(path, ".binpack.zst") {
			return fmt.Errorf("%s: expected .binpack or .binpack.zst", path)
		}
		src := &source{path: path, scale: 1, postFactor: 1, januaryQ: *januaryQ}
		if *tagSources {
			src.index = uint16(index + 1)
		}
		if val, found := scales[path]; found {
			scale, err := strconv.ParseFloat(val, 64)
			if err != nil || !(scale > 0) || math.IsInf(scale, 0) {
				return fmt.Errorf("%s: raw scale must be finite and positive", path)
			}
			src.scale = scale
			delete(scales, path)
		}
		if val, found := postFactors[path]; found {
			// A file listed more than once is accepted as in base; its factor applies to every listing.
			factor, err := strconv.ParseFloat(val, 64)
			if err != nil || !(factor > 0) || math.IsInf(factor, 0) {
				return fmt.Errorf("%s: --post-factor must be finite and positive", path)
			}
			src.postFactor = factor
			factored[path] = true
		}
		if val, found := identities[path]; found {
			bytes, err := hex.DecodeString(val)
			if err != nil || len(bytes) != 32 {
				return fmt.Errorf("%s: source SHA-256 must contain 64 hex digits", path)
			}
			src.identity = new([32]byte)
			copy(src.identity[:], bytes)
			delete(identities, path)
		}
		src.tagNew = *tagNew && src.identity == nil
		sources = append(sources, src)
	}
	if len(factored) != len(postFactors) {
		return fmt.Errorf("--post-factor refers to a file absent from the inputs")
	}
	if len(scales) != 0 || len(identities) != 0 {
		return fmt.Errorf("scale or SHA-256 refers to a file absent from the inputs")
	}

	c, err := newConverter(*conflicts)
	if err != nil {
		return err
	}
	s := stream{output: bufio.NewWriterSize(output, 256<<10), rng: rand.New(rand.NewSource(*seed)),
		keep: *keep, capacity: *shuffle, limit: *limit, prefix: *prefix}
	if *histogram {
		s.Histogram = make(map[int]uint64)
	}
	for len(sources) != 0 {
		size := min(*workers, len(sources))
		if err := s.group(sources[:size], *workers, c); err != nil {
			return err
		}
		if s.outputClosed || (s.limit != 0 && s.Decoded == s.limit) {
			break
		}
		sources = sources[size:]
	}
	if s.outputClosed {
		return nil
	}
	if s.Eligible < s.prefix {
		return fmt.Errorf("%s: eligible prefix needs %d records, found %d", flags.Arg(0), s.prefix, s.Eligible)
	}
	s.rng.Shuffle(len(s.buffer), func(i, j int) {
		s.buffer[i], s.buffer[j] = s.buffer[j], s.buffer[i]
	})
	for _, row := range s.buffer {
		if err := s.write(row); err != nil {
			return err
		}
	}
	if err := s.output.Flush(); err != nil {
		return err
	}
	return json.NewEncoder(report).Encode(&s)
}

func main() {
	// A trainer can consume just a prefix. Unwind the workers and zstd pipe
	// before exiting when the reader closes stdout.
	signal.Ignore(syscall.SIGPIPE)
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil &&
		err != flag.ErrHelp && !errors.Is(err, syscall.EPIPE) {
		fmt.Fprintln(os.Stderr, "binpack-stream:", err)
		os.Exit(1)
	}
}
