package inspection

// Design notes: optimizations considered and rejected, recorded so a future
// reader does not re-litigate them or "optimize" into a known-worse shape.
//
//  1. Combining the twenty heuristics into one alternation regexp with
//     capture-group dispatch. One engine pass instead of up to N on gated lines
//     sounds cheaper, but Go's RE2-style engine runs a union machine: one pass
//     over a twenty-branch alternation costs about the sum of the cheap
//     single-purpose patterns on a line that matches few branches. The gate plus
//     per-pattern needle masks already cut the branch count to roughly one to
//     three on gated lines, so the current design wins. Keep the masks.
//
//  2. mmap-backed scanning of cached logs. It removes the ReadAt copy for the
//     chunked path, but the kernel page cache makes pread with 256 KiB buffers
//     nearly identical in practice, and mmap adds a SIGBUS-on-truncate hazard
//     against a concurrent cache prune. Not worth the footgun.
//
//  3. Hand-rolled SIMD newline counting. bytes.Count and bytes.IndexByte are
//     already assembly-optimized on amd64 and arm64; a pure-Go word-trick loop
//     would lose. Do not replace the stdlib here.
//
//  4. Parallel ZIP extraction. archive/zip decompression is per-entry and
//     serial, but a GitHub job-log archive typically holds one entry, so
//     parallelizing would pay coordination cost on the common case. Only
//     justified if telemetry shows multi-entry archives are common.
//
//  5. Hand-coding all twenty heuristics as byte checks. The gate plus masks
//     already keep regexp evaluations rare; hand-coding all twenty buys a small
//     factor on the needle-heavy path at real behavior-drift risk. The
//     complete-literal bypass (FilterOptions.literalOnly) captures most of the
//     win for user patterns with none of the risk, sound by regexp's documented
//     LiteralPrefix contract. If hand-coding is ever pursued, keep the regexps as
//     the oracle in an exhaustive differential test (the gate_test.go harness).
//
// Index trust (SplitChunksIndexed). Offsets are verified where used (the byte
// before an anchor must be a newline); line numbers are verified structurally
// (strict monotonicity), at the first stored entry (an independent count from
// offset 0, which catches a uniform shift), and opportunistically where a
// boundary scan crosses a later entry. The retrieval layer additionally
// cross-checks the persisted index against the record's independent line total
// and byte size at load time. The honest residual: a corrupted middle entry that
// is never consulted as an anchor and never crossed by a scan cannot affect the
// result, and a coordinated corruption of both the index and the record's line
// total is not detected. Full verification would require the linear count the
// index exists to avoid; the defenses above turn the realistic silent-wrong-
// numbers failures into a fallback to the counting split.
//
// Parallel extraction (StreamErrorsParallel) reproduces the serial result by
// construction: line-aligned chunks with global line numbers, the consecutive-
// duplicate collapse re-applied at each seam, and the cap applied to the merged
// ordered stream. The parallel filter with context windows (StreamFilterParallel)
// is deliberately not implemented here: before/after context crosses seams and
// would need overhang lines stitched and deduped by global line number at merge.
// The CLI already parallelizes context-free grep across chunks (writeMatches-
// Chunked) and across jobs, so the remaining win is narrower and the seam
// stitching is the subtle part; it is left as a follow-up rather than shipped
// half-proven.
//
// 6. Parallelizing the profile scan (Block / StreamProfile) across chunks. Productive
//     only if the classification ran from an already-indexed split, because the split
//     needs line-aligned boundaries plus the same seam discipline the findings scan
//     uses. The reason not to: section blocks (a failing test's captured output, a
//     panic trace) have no seam-independent close decision — whether a line opens,
//     continues or ends a block depends on the block open at that moment — so a seam
//     would have to re-derive the block state from an overhang, which is exactly the
//     state the serial scanner exists to keep. Profiles also run per job and are
//     under the same worker pool as the findings scan, so parallelism across logs
//     already covers the common multi-job case. If it is ever pursued, the parity
//     test (TestStreamProfileMatchesBlocks) plus a chunked-vs-serial differential on
//     generated logs are the oracle, mirroring TestChunkedGrepOutputMatchesSerial.
//
// Profiles are block-scoped, not line-scoped. A line-wise filter would keep
// "error[E0425]: ..." and lose its "-->", snippet and "help:" lines, which is
// exactly the decision-relevant residue the profile exists to preserve. Retention
// is therefore: a keep line opens a block, everything inside it is retained until
// the block's own end condition (blank line or next top-level result), and drop
// rules never fire inside an open block. The block line cap bounds a section that
// would otherwise absorb a whole log; the cap splits rather than truncates, so the
// result that follows the cap is not lost.
