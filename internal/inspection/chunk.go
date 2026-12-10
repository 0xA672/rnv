package inspection

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"hash/fnv"
	"io"
	"sort"
	"sync"
)

// LineIndexStep is the byte spacing of a sparse line index: one entry per
// quarter-megabyte keeps a 256 MiB log's index at about a thousand entries.
const LineIndexStep = 256 << 10

// LineIndexEntry records where one line of a log starts.
type LineIndexEntry struct {
	// Offset is the byte offset of the line's first byte: either 0 or just
	// past a newline.
	Offset int64 `json:"off"`
	// Line is the 1-based number of that line, counted the way the line
	// scanner counts: a line longer than the scan limit is still one line.
	Line int64 `json:"line"`
}

var newlineByte = []byte{'\n'}

// Scan buffers are fixed-size and never escape the split that uses them, so a
// pool keeps repeated chunked scans of many logs from allocating megabytes of
// short-lived buffers per split. Two sizes cover the piece scan (256 KiB) and
// the boundary probes (64 KiB).
var (
	scanBufPool  = sync.Pool{New: func() any { b := make([]byte, 256<<10); return &b }}
	probeBufPool = sync.Pool{New: func() any { b := make([]byte, 64<<10); return &b }}
)

// LineIndexBuilder accumulates a sparse line index while a log is written. It
// is fed the chunks a writer receives, in order, and records, for every
// LineIndexStep bytes, the first line boundary at or after that mark together
// with that line's number. A later chunked scan uses the entries to find
// line-aligned boundaries without re-reading the log.
//
// It also fingerprints the document it describes (see Fingerprint), so a later
// scan can tell a usable index from one that no longer matches its file.
//
// The implicit first entry is {0, 1} and is not stored.
type LineIndexBuilder struct {
	step    int64
	next    int64
	pos     int64
	lines   int64
	entries []LineIndexEntry
	// head and tail hold the first and last indexFingerprintWindow bytes of the
	// stream for the document fingerprint.
	head []byte
	tail []byte
}

// NewLineIndexBuilder returns a builder recording one entry every step bytes.
func NewLineIndexBuilder(step int64) *LineIndexBuilder {
	if step <= 0 {
		step = LineIndexStep
	}
	return &LineIndexBuilder{step: step, next: step}
}

// Add consumes the next chunk of the stream, which must be in order and
// without gaps, and returns the number of newlines it contains.
//
// Newlines are counted once per chunk, not once per mark: a cursor remembers
// how far into p has already been counted, and each resolved mark extends it
// over the disjoint span since the previous boundary. A reader that hands over
// large slices therefore costs one pass over the chunk regardless of how many
// marks fall inside it.
func (b *LineIndexBuilder) Add(p []byte) int64 {
	if len(p) == 0 {
		return 0
	}
	// Keep the stream's head and tail for the document fingerprint. Only the
	// newest window of bytes is retained, so this costs a few kilobytes of copy
	// per chunk regardless of log size.
	if len(b.head) < indexFingerprintWindow {
		need := indexFingerprintWindow - len(b.head)
		if need > len(p) {
			need = len(p)
		}
		b.head = append(b.head, p[:need]...)
	}
	b.tail = append(b.tail, p...)
	if len(b.tail) > indexFingerprintWindow {
		b.tail = append(b.tail[:0], b.tail[len(b.tail)-indexFingerprintWindow:]...)
	}
	var (
		cursor  int   // bytes of p already counted, p[:cursor]
		counted int64 // newlines in p[:cursor]
	)
	if b.step > 0 {
		for b.next < b.pos+int64(len(p)) {
			local := b.next - b.pos
			if local < 0 {
				// A line longer than the step pushed the mark into an earlier
				// chunk; the first boundary in this chunk is still at or after it.
				local = 0
			}
			j := bytes.IndexByte(p[local:], '\n')
			if j < 0 {
				// The line that crosses the mark has not ended yet.
				break
			}
			// end is one past the boundary newline. Marks resolve in order, so
			// end never moves backwards and the delta count is over fresh bytes.
			end := int(local) + j + 1
			counted += int64(bytes.Count(p[cursor:end], newlineByte))
			cursor = end
			offset := b.pos + int64(end)
			// counted includes the boundary newline, so the line after it is
			// b.lines + counted + 1.
			//
			// A line longer than the step resolves several marks to the same
			// boundary; keep one entry for it, so entries stay strictly
			// increasing.
			if n := len(b.entries); n == 0 || offset > b.entries[n-1].Offset {
				b.entries = append(b.entries, LineIndexEntry{
					Offset: offset,
					Line:   b.lines + counted + 1,
				})
			}
			b.next += b.step
		}
	}
	// The tail past the last resolved boundary completes the single pass.
	newlines := counted + int64(bytes.Count(p[cursor:], newlineByte))
	b.lines += newlines
	b.pos += int64(len(p))
	return newlines
}

// Entries returns the recorded entries, in strictly increasing offset order.
// An entry at the end of the stream is dropped: it would name a line that does
// not exist, and a chunk may not start past the last byte.
func (b *LineIndexBuilder) Entries() []LineIndexEntry {
	for len(b.entries) > 0 && b.entries[len(b.entries)-1].Offset >= b.pos {
		b.entries = b.entries[:len(b.entries)-1]
	}
	return b.entries
}

// indexFingerprintWindow is how much of the log's head and tail the document
// fingerprint covers. Four kilobytes each is enough to notice a different or
// rewritten file at a trivial read cost, while the entries themselves bind the
// numbers to this exact log.
const indexFingerprintWindow = 4 << 10

// indexFingerprint hashes one index document: the described log's byte size, its
// first and last window bytes, and every entry's offset and line number.
//
// The fingerprint is the cheap, whole-document complement to the split's
// per-use checks. Those catch a first entry that shifted and any anchor a scan
// happens to cross; a stored anchor whose Line was flipped and never crossed
// would otherwise be trusted. Binding the entries to a hash verified up front
// makes a damaged document fall back to the parallel split, which recomputes
// every number from the file.
func indexFingerprint(size int64, head, tail []byte, entries []LineIndexEntry) uint64 {
	h := fnv.New64a()
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], uint64(size))
	h.Write(buf[:])
	h.Write(head)
	h.Write(tail)
	for _, e := range entries {
		binary.LittleEndian.PutUint64(buf[:], uint64(e.Offset))
		h.Write(buf[:])
		binary.LittleEndian.PutUint64(buf[:], uint64(e.Line))
		h.Write(buf[:])
	}
	return h.Sum64()
}

// Fingerprint returns the document fingerprint for the entries recorded so far.
func (b *LineIndexBuilder) Fingerprint() uint64 {
	return indexFingerprint(b.pos, b.head, b.tail, b.Entries())
}

// verifyIndexFingerprint recomputes the document fingerprint from the file and
// reports whether the stored one matches it. A zero stored hash means the record
// predates fingerprints: nothing to verify, and the per-use checks still apply.
func verifyIndexFingerprint(ctx context.Context, r io.ReaderAt, size int64, entries []LineIndexEntry, stored uint64) (bool, error) {
	if stored == 0 {
		return true, nil
	}
	head, tail, err := readIndexWindow(ctx, r, size)
	if err != nil {
		return false, err
	}
	return indexFingerprint(size, head, tail, entries) == stored, nil
}

// readIndexWindow returns the head and tail windows a fingerprint covers. The
// two reads are what makes the fingerprint cheap to verify.
func readIndexWindow(ctx context.Context, r io.ReaderAt, size int64) (head, tail []byte, err error) {
	window := int64(indexFingerprintWindow)
	if size < window {
		window = size
	}
	head, err = readIndexSpan(ctx, r, 0, window)
	if err != nil {
		return nil, nil, err
	}
	tail, err = readIndexSpan(ctx, r, size-window, window)
	if err != nil {
		return nil, nil, err
	}
	return head, tail, nil
}

// readIndexSpan reads exactly n bytes at off, tolerating a short final read.
func readIndexSpan(ctx context.Context, r io.ReaderAt, off, n int64) ([]byte, error) {
	if n <= 0 {
		return nil, nil
	}
	buf := make([]byte, n)
	read := 0
	for read < len(buf) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		k, err := r.ReadAt(buf[read:], off+int64(read))
		read += k
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, err
		}
		if k == 0 {
			return nil, io.ErrNoProgress
		}
	}
	return buf[:read], nil
}

// Chunk is a byte range of a log that starts on a line boundary.
type Chunk struct {
	// Offset is the byte offset where the chunk's first line starts.
	Offset int64
	// Length is the chunk's size in bytes.
	Length int64
	// FirstLine is the 1-based line number of the line at Offset.
	FirstLine int
}

// SplitChunks divides size bytes into at most parts line-aligned ranges.
//
// Matching is per line, so a chunk may only begin where a line begins, and the
// merged output keeps serial line numbers only if each chunk knows the number of
// its first line. One sequential pass establishes both, which is what makes a
// chunked scan cost one extra read rather than one extra full match pass: the
// pass is newline counting and nothing else.
//
// ctx must not be nil; it is checked as the pass proceeds, so cancelling a
// split of a very large log does not wait for the whole file.
func SplitChunks(ctx context.Context, r io.ReaderAt, size int64, parts int) ([]Chunk, error) {
	if parts < 1 {
		parts = 1
	}
	if size <= 0 {
		return []Chunk{{FirstLine: 1}}, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if parts == 1 {
		// A single part has no interior boundary to find, so scanning the file
		// to discover that would be a full pass for nothing.
		return finishChunks([]Chunk{{FirstLine: 1}}, size), nil
	}
	step := size / int64(parts)
	if step <= 0 {
		step = 1
	}
	chunks := []Chunk{{FirstLine: 1}}
	// One block scan per 256 KiB replaces one ReadSlice call per line: only the
	// newline positions matter here, so a line that spans blocks needs no carry
	// and a line longer than the buffer needs no special case.
	bp := scanBufPool.Get().(*[]byte)
	defer scanBufPool.Put(bp)
	buf := *bp
	var (
		offset int64
		lines  int
		next   = step
		blocks int
	)
	for offset < size && len(chunks) < parts {
		blocks++
		if err := ctxDone(ctx, blocks); err != nil {
			return nil, err
		}
		n, err := r.ReadAt(buf, offset)
		if n > 0 {
			block := buf[:n]
			for i := 0; i < len(block); {
				j := bytes.IndexByte(block[i:], '\n')
				if j < 0 {
					break
				}
				i += j + 1
				lines++
				pos := offset + int64(i)
				// Every newline is a candidate boundary; place it when it has
				// passed the next target and is strictly past the previous one.
				if pos >= next && pos > chunks[len(chunks)-1].Offset {
					chunks = append(chunks, Chunk{Offset: pos, FirstLine: lines + 1})
					next += step
					if len(chunks) == parts {
						// All boundaries are placed: whatever remains belongs to
						// the last chunk, so stop reading.
						return finishChunks(chunks, size), nil
					}
				}
			}
			offset += int64(n)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				// A final line without a delimiter: no boundary after it either.
				break
			}
			return nil, err
		}
	}
	return finishChunks(chunks, size), nil
}

// splitProbeLimit bounds how far a boundary search may read from the byte it
// starts at before the parallel split hands the log to the sequential pass.
// Chunked scanning only engages at 8 MiB with at most eight parts, so a line
// this long already spans a whole chunk, and the sequential pass is the only
// one that places boundaries correctly for it.
const splitProbeLimit = 1 << 20

// parallelSplitMinBytes is the size below which the sequential pass is used:
// goroutines and probe reads cost more than they save on a small log.
const parallelSplitMinBytes = 256 << 10

// maxSplitPieces caps the pieces a parallel split is cut into, and with it the
// probe reads and buffers it costs.
const maxSplitPieces = 16

// SplitChunksParallel returns exactly what SplitChunks returns, without the
// single sequential pass over the log.
//
// The file is cut into pieces at line starts. Each piece is counted on its own
// goroutine, and each worker also records, for every chunk target that falls in
// its piece, the first line start at or after that target and how many newlines
// precede it inside the piece. Prefix sums over the per-piece newline totals
// then turn those counts into line numbers, so one pass establishes both the
// boundaries and their line numbers, as the sequential pass does, but in
// parallel.
//
// Anything the parallel shape cannot answer exactly — a line long enough to
// span two targets, a piece boundary that is not near a line start, a read
// error — is handed to SplitChunks, which is always correct. The result is
// therefore identical to SplitChunks by construction, and the tests pin it.
func SplitChunksParallel(ctx context.Context, r io.ReaderAt, size int64, parts int) ([]Chunk, error) {
	chunks, _, _, err := splitChunksParallelMarked(ctx, r, size, parts, false)
	return chunks, err
}

// SplitChunksParallelIndexed returns what SplitChunksParallel returns together
// with the sparse line index its counting pass established for free, plus that
// index's fingerprint. Persisting the index turns the next scan of the same log
// from two passes into a handful of probe reads (see cache.Store.SaveLineIndex).
//
// Degenerate shapes — a line spanning the probe limit, a gap between piece
// boundaries — still return correct chunks but no index: they take the sequential
// fallback, which has no per-piece counts to contribute. A caller must therefore
// treat a nil index as "nothing to persist", not as an error.
func SplitChunksParallelIndexed(ctx context.Context, r io.ReaderAt, size int64, parts int) ([]Chunk, []LineIndexEntry, uint64, error) {
	return splitChunksParallelMarked(ctx, r, size, parts, true)
}

// splitChunksParallelMarked is the shared body of the two entry points. It
// records the sparse index only when wantIndex is set, so the plain split keeps
// its allocation profile.
func splitChunksParallelMarked(ctx context.Context, r io.ReaderAt, size int64, parts int, wantIndex bool) ([]Chunk, []LineIndexEntry, uint64, error) {
	if parts < 1 {
		parts = 1
	}
	if size <= 0 {
		return []Chunk{{FirstLine: 1}}, nil, 0, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, 0, err
	}
	if parts == 1 || size < parallelSplitMinBytes {
		chunks, err := SplitChunks(ctx, r, size, parts)
		return chunks, nil, 0, err
	}
	step := size / int64(parts)
	if step <= 0 {
		step = 1
	}
	pieces := parts
	if pieces > maxSplitPieces {
		pieces = maxSplitPieces
	}

	// Piece starts: offset 0, then the first line start at or after each
	// k*size/pieces. They are non-decreasing, and a line that spans two piece
	// boundaries makes the piece between them empty, which is fine.
	starts := make([]int64, pieces+1)
	starts[pieces] = size
	for k := 1; k < pieces; k++ {
		start, ok, err := lineStartAtOrAfter(ctx, r, size, size*int64(k)/int64(pieces))
		if err != nil {
			return nil, nil, 0, err
		}
		if !ok || start < starts[k-1] {
			chunks, err := SplitChunks(ctx, r, size, parts)
			return chunks, nil, 0, err
		}
		starts[k] = start
	}

	// Targets are the same multiples of step the sequential pass waits for,
	// each handled by the piece that contains it.
	results := make([]pieceResult, pieces)
	var wg sync.WaitGroup
	wg.Add(pieces)
	for k := 0; k < pieces; k++ {
		lo, hi := starts[k], starts[k+1]
		var targets []int64
		for j := int64(1); j < int64(parts); j++ {
			if t := j * step; t >= lo && t < hi {
				targets = append(targets, t)
			}
		}
		go func(k int, targets []int64) {
			defer wg.Done()
			results[k] = scanPiece(ctx, r, size, lo, hi, targets, wantIndex)
		}(k, targets)
	}
	wg.Wait()

	chunks := []Chunk{{FirstLine: 1}}
	var marks []LineIndexEntry
	lineBase := int64(1) // 1-based number of the line at starts[k]
	for k := 0; k < pieces; k++ {
		res := results[k]
		if res.err != nil {
			return nil, nil, 0, res.err
		}
		if res.tooFar {
			chunks, err := SplitChunks(ctx, r, size, parts)
			return chunks, nil, 0, err
		}
		if wantIndex {
			// Piece-local marks become document marks: offset by the piece start,
			// line by the piece's first line. The guard keeps the document strict
			// even if a degenerate shape produced two marks for one boundary.
			for _, e := range res.index {
				g := LineIndexEntry{Offset: starts[k] + e.Offset, Line: lineBase + e.Line - 1}
				if n := len(marks); n > 0 && (g.Offset <= marks[n-1].Offset || g.Line <= marks[n-1].Line) {
					continue
				}
				marks = append(marks, g)
			}
		}
		for _, hit := range res.hits {
			if !hit.found {
				// The last line has no delimiter: no boundary at or after this
				// target, and none after it either.
				return finishChunks(chunks, size), nil, 0, nil
			}
			if hit.offset <= chunks[len(chunks)-1].Offset {
				// One line spans two targets. The sequential pass would put the
				// second boundary after that line, which cannot be known from
				// the counts gathered here.
				chunks, err := SplitChunks(ctx, r, size, parts)
				return chunks, nil, 0, err
			}
			chunks = append(chunks, Chunk{Offset: hit.offset, FirstLine: int(lineBase + hit.lines)})
		}
		lineBase += res.total
	}
	chunks = finishChunks(chunks, size)
	if !wantIndex || len(marks) == 0 {
		return chunks, nil, 0, nil
	}
	head, tail, err := readIndexWindow(ctx, r, size)
	if err != nil {
		// The index is a bonus: a failure to fingerprint it must never fail the
		// split the caller actually asked for.
		return chunks, nil, 0, nil
	}
	return chunks, marks, indexFingerprint(size, head, tail, marks), nil
}

// SplitPieces divides size bytes into at most parts line-aligned pieces and
// returns their start offsets followed by a sentinel of size.
//
// Unlike SplitChunks and SplitChunksParallel it never counts newlines, so a
// caller that can renumber its own output after a barrier — error extraction
// does — gets a line-aligned tiling for the cost of a few probe reads instead of
// a full read pass. With a usable index the boundaries come from boundaryNear;
// otherwise from lineStartAtOrAfter probes.
//
// A target neither source can resolve (a line longer than the probe limit) ends
// the tiling early: the remaining range becomes the last piece. That costs
// parallelism on such a degenerate log but not correctness, because the pieces
// still tile the file on line starts.
func SplitPieces(ctx context.Context, r io.ReaderAt, size int64, parts int, index []LineIndexEntry, hash uint64) ([]int64, error) {
	if parts < 1 {
		parts = 1
	}
	if size <= 0 {
		return []int64{0}, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if parts > maxSplitPieces {
		parts = maxSplitPieces
	}
	if parts == 1 {
		return []int64{0, size}, nil
	}
	step := size / int64(parts)
	if step <= 0 {
		step = 1
	}
	useIndex := len(index) > 0 && indexWellFormed(index, size)
	if useIndex {
		ok, err := verifyIndexFingerprint(ctx, r, size, index, hash)
		if err != nil {
			return nil, err
		}
		useIndex = ok
	}
	// The probe buffer is only needed while the index is in use; a later flip to
	// probes uses the pool directly.
	var buf []byte
	if useIndex {
		bp := probeBufPool.Get().(*[]byte)
		defer probeBufPool.Put(bp)
		buf = *bp
	}
	starts := make([]int64, 0, parts+1)
	starts = append(starts, 0)
	for target := step; len(starts) < parts && target < size; target += step {
		var (
			offset int64
			ok     bool
		)
		if useIndex {
			o, _, status, err := boundaryNear(ctx, r, size, index, target, buf)
			if err != nil {
				return nil, err
			}
			switch status {
			case indexOK:
				offset, ok = o, true
			case indexNoBoundary:
				// The last line has no delimiter: no boundary at or after target,
				// and none after it either.
				starts = append(starts, size)
				return starts, nil
			default:
				// The index does not describe this file: stop trusting it and
				// resolve this and later targets with probes.
				useIndex = false
			}
		}
		if !useIndex {
			o, found, err := lineStartAtOrAfter(ctx, r, size, target)
			if err != nil {
				return nil, err
			}
			offset, ok = o, found
		}
		if !ok {
			break
		}
		if offset > starts[len(starts)-1] {
			starts = append(starts, offset)
		}
	}
	starts = append(starts, size)
	return starts, nil
}

// finishChunks fills in each chunk's length from the next chunk's offset.
func finishChunks(chunks []Chunk, size int64) []Chunk {
	for i := range chunks {
		end := size
		if i+1 < len(chunks) {
			end = chunks[i+1].Offset
		}
		chunks[i].Length = end - chunks[i].Offset
	}
	return chunks
}

// lineStartAtOrAfter returns the first offset at or after at where a line
// starts: the byte after the first newline at or after at-1. It reads at most
// splitProbeLimit bytes and reports ok=false when no newline turns up in that
// window.
func lineStartAtOrAfter(ctx context.Context, r io.ReaderAt, size, at int64) (int64, bool, error) {
	if at <= 0 {
		return 0, true, nil
	}
	if at > size {
		return 0, false, nil
	}
	bp := probeBufPool.Get().(*[]byte)
	defer probeBufPool.Put(bp)
	buf := *bp
	pos := at - 1
	stop := pos + splitProbeLimit
	if stop > size {
		stop = size
	}
	for pos < stop {
		if err := ctx.Err(); err != nil {
			return 0, false, err
		}
		want := int64(len(buf))
		if stop-pos < want {
			want = stop - pos
		}
		n, err := r.ReadAt(buf[:want], pos)
		if n > 0 {
			if j := bytes.IndexByte(buf[:n], '\n'); j >= 0 {
				return pos + int64(j) + 1, true, nil
			}
			pos += int64(n)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return 0, false, err
		}
		if n == 0 {
			return 0, false, io.ErrNoProgress
		}
	}
	return 0, false, nil
}

// boundaryHit is what a worker found for one chunk target.
type boundaryHit struct {
	// offset is the first line start at or after the target.
	offset int64
	// lines is the number of newlines between the start of the piece and
	// offset.
	lines int64
	// found is false when the log ends before any line start at or after the
	// target.
	found bool
}

// pieceResult is one worker's findings for its piece of the log.
type pieceResult struct {
	// total is the number of newlines in the piece.
	total int64
	// hits has one entry per target assigned to the piece, in order.
	hits []boundaryHit
	// index holds the sparse line marks this piece's counting pass established:
	// offsets relative to the piece start, lines relative to its first line.
	index []LineIndexEntry
	// tooFar is set when a boundary search had to read past splitProbeLimit.
	tooFar bool
	err    error
}

// scanPiece counts the newlines in [start, end) and locates the boundary for
// each target. A target's boundary may lie past end — the line crossing it can
// continue into the next piece — so the counts for targets include those extra
// bytes while total does not; the merge adds them up per piece, so every
// newline is counted once.
func scanPiece(ctx context.Context, r io.ReaderAt, size, start, end int64, targets []int64, wantIndex bool) pieceResult {
	res := pieceResult{hits: make([]boundaryHit, len(targets))}
	bp := scanBufPool.Get().(*[]byte)
	defer scanBufPool.Put(bp)
	buf := *bp
	// When the caller wants the index, the counting pass already sees every byte
	// of the piece, so recording it costs one lookup per block rather than a
	// second read. The plain split keeps its original per-block cost.
	var idx *LineIndexBuilder
	if wantIndex {
		idx = NewLineIndexBuilder(LineIndexStep)
	}
	var (
		pos   = start
		count int64 // newlines in [start, pos)
		total int64 // newlines in [start, min(pos, end))
		ti    int
	)
	// A target exactly at the piece start is its own boundary: the byte before
	// a piece start is the newline that ended the previous line.
	for ti < len(targets) && targets[ti]-1 < start {
		res.hits[ti] = boundaryHit{offset: start, found: true}
		ti++
	}
	for pos < size && (ti < len(targets) || pos < end) {
		if err := ctx.Err(); err != nil {
			res.err = err
			return res
		}
		n, err := r.ReadAt(buf, pos)
		if n > 0 {
			block := buf[:n]
			// Targets resolve in order within a block, so their boundaries do
			// not move backwards: a cursor counts each newline of the block at
			// most once for the targets, instead of recounting from the block
			// start for every target that shares it.
			cursor := 0
			var counted int64
			for ti < len(targets) && targets[ti]-1 < pos+int64(n) {
				skip := targets[ti] - 1 - pos
				if skip < 0 {
					skip = 0
				}
				j := bytes.IndexByte(block[skip:], '\n')
				if j < 0 {
					// The line crossing this target goes on into the next block.
					break
				}
				q := skip + int64(j)
				counted += int64(bytes.Count(block[cursor:q+1], newlineByte))
				cursor = int(q + 1)
				res.hits[ti] = boundaryHit{
					offset: pos + q + 1,
					// The newline that ends the crossing line is counted too:
					// the line after it is one more.
					lines: count + counted,
					found: true,
				}
				ti++
			}
			// One pass serves both purposes when the index is wanted: the builder
			// returns the block's newline count, which is exactly what the counter
			// needs, and records the marks that fall in it. Without an index the
			// block is counted directly.
			if idx != nil {
				count += idx.Add(block)
			} else {
				count += int64(bytes.Count(block, newlineByte))
			}
			if pos < end {
				within := int64(n)
				if pos+within > end {
					within = end - pos
				}
				total += int64(bytes.Count(block[:within], newlineByte))
			}
			pos += int64(n)
		}
		if ti < len(targets) && pos >= end && pos-(targets[ti]-1) > splitProbeLimit {
			res.tooFar = true
			return res
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			res.err = err
			return res
		}
		if n == 0 {
			res.err = io.ErrNoProgress
			return res
		}
	}
	res.total = total
	if idx == nil {
		return res
	}
	// A block may run past end while a target is resolved, so marks past the
	// piece boundary belong to the next piece and are dropped here.
	for _, e := range idx.Entries() {
		if e.Offset < end-start {
			res.index = append(res.index, e)
		}
	}
	return res
}

// SplitChunksIndexed is SplitChunks for a log whose sparse line index is known.
// Instead of one sequential pass over the whole file it consults the index for
// the line number near each target boundary and reads only from the nearest
// entry up to the boundary, so a chunked scan of a huge log costs one read of
// the log rather than two.
//
// The index is trusted only after it is checked: its entries must be strictly
// increasing and inside the file; the first stored entry's line number is
// verified against an independent newline count from the start of the file
// (which catches a uniform shift of every Line value for one bounded read);
// every entry used as an anchor must sit just past a newline in the file
// itself; and any later entry a boundary scan crosses is verified against the
// running count. Anything else falls back to SplitChunksParallel, which
// returns what SplitChunks returns. A log without an index takes the same
// fallback. The honest guarantee is: offsets are verified where used, and line
// numbers are verified structurally, at the first entry, and opportunistically
// where scans cross entries — a corrupted entry that is never consulted cannot
// affect the result.
//
// Unlike SplitChunks, a target whose boundary duplicates the previous chunk's
// offset still consumes its target: a line spanning several targets can
// therefore yield fewer chunks here than the sequential split would produce.
// The chunks still tile the file with correct line numbers; only the degree of
// parallelism differs on such degenerate logs, and the probe limit below hands
// those to the parallel split anyway.
func SplitChunksIndexed(ctx context.Context, r io.ReaderAt, size int64, parts int, index []LineIndexEntry, hash uint64) ([]Chunk, error) {
	if parts < 1 {
		parts = 1
	}
	if size <= 0 {
		return []Chunk{{FirstLine: 1}}, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(index) == 0 || !indexWellFormed(index, size) {
		return SplitChunksParallel(ctx, r, size, parts)
	}
	// The document fingerprint is checked before any entry is trusted: a stored
	// document that no longer describes this file (a torn record, or an index
	// written for a different body) is dropped rather than used.
	if ok, err := verifyIndexFingerprint(ctx, r, size, index, hash); err != nil {
		return nil, err
	} else if !ok {
		return SplitChunksParallel(ctx, r, size, parts)
	}
	bp := probeBufPool.Get().(*[]byte)
	defer probeBufPool.Put(bp)
	buf := *bp
	// Anchor the chain of trust: count newlines from offset 0 to the first
	// stored entry and require its Line to agree. The implicit {0, 1} entry is
	// the only line number known without reading, so every other number is
	// ultimately relative to this check. The read is bounded by the probe
	// limit; an index whose first entry is farther than that describes a log
	// the parallel split handles better anyway.
	if index[0].Offset > splitProbeLimit {
		return SplitChunksParallel(ctx, r, size, parts)
	}
	if ok, err := firstIndexEntryHolds(ctx, r, index[0], buf); err != nil {
		return nil, err
	} else if !ok {
		return SplitChunksParallel(ctx, r, size, parts)
	}
	step := size / int64(parts)
	if step <= 0 {
		step = 1
	}
	chunks := []Chunk{{FirstLine: 1}}
	for target := step; int64(len(chunks)) < int64(parts) && target < size; target += step {
		offset, line, status, err := boundaryNear(ctx, r, size, index, target, buf)
		if err != nil {
			return nil, err
		}
		if status == indexUnusable {
			return SplitChunksParallel(ctx, r, size, parts)
		}
		if status == indexNoBoundary {
			break
		}
		if offset > chunks[len(chunks)-1].Offset {
			chunks = append(chunks, Chunk{Offset: offset, FirstLine: int(line)})
		}
	}
	return finishChunks(chunks, size), nil
}

// firstIndexEntryHolds reports whether the first stored index entry's line
// number matches an independent count of the newlines before its offset. It
// reads at most e.Offset bytes, which the caller has bounded by splitProbeLimit.
func firstIndexEntryHolds(ctx context.Context, r io.ReaderAt, e LineIndexEntry, buf []byte) (bool, error) {
	var pos, newlines int64
	for pos < e.Offset {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		want := int64(len(buf))
		if e.Offset-pos < want {
			want = e.Offset - pos
		}
		n, err := r.ReadAt(buf[:want], pos)
		if n > 0 {
			newlines += int64(bytes.Count(buf[:n], newlineByte))
			pos += int64(n)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return false, err
		}
		if n == 0 {
			return false, io.ErrNoProgress
		}
	}
	return newlines+1 == e.Line, nil
}

// indexWellFormed reports whether the entries are strictly increasing in both
// offset and line and lie inside a file of size bytes. The implicit {0, 1}
// entry is not stored, so the first stored entry must be past offset 0.
func indexWellFormed(index []LineIndexEntry, size int64) bool {
	prev := LineIndexEntry{Offset: 0, Line: 1}
	for _, e := range index {
		if e.Offset <= prev.Offset || e.Line <= prev.Line || e.Offset >= size || e.Line < 2 {
			return false
		}
		prev = e
	}
	return true
}

type indexStatus int

const (
	indexOK indexStatus = iota
	indexNoBoundary
	indexUnusable
)

// boundaryNear returns the first line boundary at or after target, with the
// 1-based number of the line that starts there. It reads from the closest
// index entry at or before target, so the bytes touched are bounded by the
// index step plus the length of the line crossing the target — and the scan
// gives up past splitProbeLimit bytes beyond the target, reporting
// indexUnusable so the caller falls back, exactly as the parallel split does
// for a line it cannot bound.
//
// A clean end of input is indexNoBoundary: the last line has no delimiter, so
// no boundary exists at or after target. Any other read error is returned as
// an error, never silently reported as "no boundary" — a transient disk failure
// must not degrade the split to fewer chunks without telling the caller.
func boundaryNear(ctx context.Context, r io.ReaderAt, size int64, index []LineIndexEntry, target int64, buf []byte) (offset, line int64, status indexStatus, err error) {
	if err := ctx.Err(); err != nil {
		return 0, 0, indexOK, err
	}
	// A line starts at S exactly when the byte before it is a newline, so the
	// first boundary at or after target is one past the first newline at or
	// after target-1. The scan must therefore start strictly before target.
	goal := target - 1
	if goal < 0 {
		goal = 0
	}
	// The last entry before target; the implicit {0, 1} precedes them all.
	from := LineIndexEntry{Offset: 0, Line: 1}
	next := sort.Search(len(index), func(i int) bool { return index[i].Offset >= target })
	if next > 0 {
		from = index[next-1]
	}
	if from.Offset > 0 {
		var prev [1]byte
		if _, readErr := r.ReadAt(prev[:], from.Offset-1); readErr != nil || prev[0] != '\n' {
			// The index does not describe this file.
			return 0, 0, indexUnusable, nil
		}
	}
	pos, lines := from.Offset, from.Line
	for pos < size {
		if err := ctx.Err(); err != nil {
			return 0, 0, indexOK, err
		}
		n, readErr := r.ReadAt(buf, pos)
		if n > 0 {
			block := buf[:n]
			skip := int64(0)
			if goal > pos {
				skip = goal - pos
				if skip > int64(n) {
					skip = int64(n)
				}
			}
			if j := bytes.IndexByte(block[skip:], '\n'); j >= 0 {
				// Count the boundary newline too: the line that starts after it
				// is one more than the line at from.Offset plus the newlines in
				// between.
				lines += int64(bytes.Count(block[:skip+int64(j)+1], newlineByte))
				boundary := pos + skip + int64(j) + 1
				// When the boundary is itself a stored entry, its line number
				// is independently known: verify it rather than trust it.
				if next < len(index) && index[next].Offset == boundary && index[next].Line != lines {
					return 0, 0, indexUnusable, nil
				}
				return boundary, lines, indexOK, nil
			}
			// Tripwire: any stored entry this block passes must agree with the
			// running count. With the default step a scan rarely crosses one,
			// so this is a cheap check, not a full verification — the first
			// entry's count and the record's line total are the main defenses.
			for next < len(index) && index[next].Offset <= pos+int64(n) {
				e := index[next]
				if e.Offset >= pos && lines+int64(bytes.Count(block[:e.Offset-pos], newlineByte)) != e.Line {
					return 0, 0, indexUnusable, nil
				}
				next++
			}
			lines += int64(bytes.Count(block, newlineByte))
			pos += int64(n)
			if pos-goal > splitProbeLimit {
				// The line crossing the target is longer than the probe budget;
				// hand the log to the split that bounds its reads.
				return 0, 0, indexUnusable, nil
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return 0, 0, indexOK, readErr
		}
		if n == 0 {
			return 0, 0, indexOK, io.ErrNoProgress
		}
	}
	// The last line has no delimiter, so there is no boundary after target.
	return 0, 0, indexNoBoundary, nil
}
