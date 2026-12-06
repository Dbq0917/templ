// Package pagearchive rebuilds full-page archiving for a content site as two
// explicit layers.
//
// The first layer is the warm queue (WarmQueue and WarmCache). Preheat batches
// are enqueued in arrival order into a FIFO queue, drained by a bounded worker
// pool so a wave of dozens of pages no longer fans out into unbounded
// on-the-fly rendering that saturates the machines. Rendering of one URL is
// coalesced inside a process, and every finished page is handed down to the
// second layer.
//
// The second layer is the durable base archive (BaseStore), the single "base
// copy" (底本) keyed by article address. Each committed page is a complete,
// checksummed record published with a temporary file plus atomic rename, so a
// process killed mid-write leaves only ignored temporary files and a half
// written page can never be served as a full article. Two machines sharing the
// same root directory serialize commits with a file lock and converge on one
// canonical record per URL: when both machines assemble the same page, the
// second commit is detected as a duplicate and merged instead of producing
// another copy. A persisted index with monotonic arrival sequences drives
// count-based retention (MaxEntries): once the number of archived pages passes
// the ceiling, the oldest arrivals are evicted first. The legacy monolithic
// single-file archive format (SchemaVersion 1) can be imported into the new
// layout with BaseStore.ImportLegacy.
//
// Archive is the facade that wires the two layers together. Its Ensure method
// answers a request from the warm cache, then from the durable base archive
// (so a cold start after a restart serves previously warmed pages without
// assembling them again), and only renders on a real miss.
package pagearchive
