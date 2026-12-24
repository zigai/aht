// Package registry is AHT's session state engine.
//
// Programs that only read the running tracker should use package client or
// package aht instead.
//
// # Model
//
// An [Observation] carries one kind of [Evidence]: a native [Report], a process
// [Sighting], a terminal [Placement], a native catalog [Listing], a screen
// [Reading], or a presence [Verification]. A [Reducer] built from injected
// [Rules] folds observations into [Session] values. [ActivityAuthority] decides
// whether hook reports, terminal readings, or screen readings own a session's
// activity.
//
// # Storage
//
// State is a snapshot file ([StoreSchemaVersion]) plus a journal next to it,
// named after the snapshot with a .journal.jsonl suffix. Both belong together
// when moving or backing up an instance.
//
//   - [MemoryStore] is the live state held by the tracker. It applies pending
//     journal entries before each operation. It journals consumer-visible
//     changes, native reports, and administrative commands. It writes a compact
//     snapshot after consumer-visible changes settle (500 ms, 2 s maximum), at
//     most once every 30 s while they keep arriving, and a final one on shutdown.
//     Non-report heartbeats that only refresh evidence timestamps are neither
//     journaled nor written promptly; they are persisted with the next snapshot
//     or at most once a minute.
//   - [Journal] handles writes from callers that are not the tracker: it appends
//     fsynced entries (at most 64 MiB) while a tracker owns the store, and
//     otherwise folds the snapshot and journal under the store lock and
//     checkpoints it.
//   - [FileStore] only reads. Reads fold the snapshot and pending journal
//     entries, so they include writes the tracker has not processed yet.
//
// GC and reset are journal commands too, so an unreachable tracker cannot
// restore removed sessions. Snapshots with another schema version are rejected.
//
// # Retention
//
// The registry is the current state. A gone session with only process
// identity is removed as part of the batch that ends it, and its process is
// remembered as ended: a later native report from that process matches no
// session and fails with [ErrProcessEnded], or is dropped from a batch, instead
// of creating one. A gone session with a native identity stays as a tombstone
// so late native reports from the ended incarnation are rejected. [MemoryStore]
// forgets both after [MemoryStoreOptions].TombstoneTTL ([DefaultTombstoneTTL]
// by default), including when it opens an older store; GC with the same age
// does the same without a tracker.
package registry
