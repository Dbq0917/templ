// Package detailstream provides resumable, bounded streaming for server-rendered
// detail pages.
//
// A page is rendered as an ordered sequence of blocks. Progress is persisted
// after each block becomes a complete HTML fragment. A disconnected client,
// deadline, or render failure stops later blocks, releases the request handle,
// and leaves a complete-looking recovery page that identifies the unfinished
// checkpoint. A shared Store allows another process or instance to read the
// same conclusion and resume from the next block.
package detailstream
