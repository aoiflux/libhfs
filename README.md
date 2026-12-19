# libhfs

libhfs reads HFS+, HFSX and classic HFS volumes and disk images with strong
validation, typed errors, and an API designed for tooling, forensics workflows,
and systems integration.

## Why libhfs

- Zero external dependencies (Go standard library only)
- Read-only, parser-first API for safe integration into analysis tools
- Strong bounds checking and corruption-aware parsing
- Never silent about damage: every call returns what the volume holds or an
  error saying what it could not read, and steps over damage only when asked to
  and told whom to report it to
- Typed errors for robust caller-side handling
- Practical examples for metadata, traversal, and extraction workflows

## Installation

```bash
go get github.com/aoiflux/libhfs
```

## Quick Start

```go
package main

import (
	"fmt"
	"log"
	"os"

	"github.com/aoiflux/libhfs"
)

func main() {
	img, err := os.Open("disk.img") // or raw device path
	if err != nil {
		log.Fatal(err)
	}
	defer img.Close()

	vol, err := libhfs.Open(img)
	if err != nil {
		log.Fatal(err)
	}
	defer vol.Close()

	fmt.Printf("Volume kind: %s\n", vol.Kind())

	entries, err := vol.ReadDir("/")
	if err != nil {
		log.Fatal(err)
	}

	for _, e := range entries {
		kind := "FILE"
		if e.IsDirectory {
			kind = "DIR"
		}
		fmt.Printf("[%s] %s (CNID %d)\n", kind, e.Name, e.CNID)
	}
}
```

## Feature Support

Implemented:

- HFS+, HFSX and classic HFS volume parsing and validation
- HFS wrapper volumes with an embedded HFS+ filesystem
- Catalog and Extents B-tree header parsing
- Catalog traversal (full walk, path lookup, CNID lookup)
- Directory listing by path and CNID
- Data fork and resource fork extent resolution (including overflow extents)
- File reads via `Read`, `ReadAt`, and `ReadAll`
- Path reconstruction via `PathForCNID`
- Per-file MACB timestamps on every catalog record
- HFS+ Unicode name comparison semantics and HFSX case-sensitive mode handling
- Inline `com.apple.decmpfs` decompression support (raw + zlib inline payloads)
- Typed error model using standard Go wrapping (`errors.Is` / `errors.As`)

- Keyed B-tree descent for catalog, extents and attributes lookups, with
  fragmented B-tree files addressed correctly
- Safe for concurrent readers, with bounded record and B-tree node caches
- Extended attributes: listing, reading and whole-volume walking, including
  fork-backed values spanning extension records
- decmpfs decompression for inline and resource-fork payloads, with a registry
  for codecs outside the standard library
- Deleted-record recovery from B-tree node slack, free nodes and unallocated
  blocks, with confidence grading and stale-copy filtering
- POSIX ownership and mode, Finder metadata, symbolic links, and hard links to
  files and to directories, resolved through both private stores
- Allocation bitmap access
- Byte-range addressing: extents resolved to image offsets, with file slack
  reported separately, correct on wrapper and classic HFS volumes
- Whole-catalog traversal with paths, resolved once per directory rather than
  once per record
- Composite file identity and the volume's stored identifier and derived UUID,
  for correlating two readings of a volume
- JSON-encodable volume report
- Mac OS Roman decoding for classic HFS names
- Damaged volumes: strict calls that stop at the first loss with its location,
  and walks with options that read what they can and report each skip with a
  typed reason
- Allocation guard against implausible on-disk sizes

Current limitations:

- Read-only library (no write or repair operations)
- The journal is not read, so pre-commit metadata on a journaled volume is not
  examined
- LZVN, LZFSE and LZBITMAP decmpfs codecs are not built in — register your own
- Resource-fork decompression is implemented from published descriptions and
  has not been validated against a macOS-produced compressed file
- The displayed volume UUID is derived from the published algorithm rather than
  stored on the volume; it agrees with util-linux's independent implementation
  of that derivation on every corpus image, but has not been compared against
  what macOS itself displays
- ACLs in `com.apple.system.Security` are returned as opaque bytes
- Classic HFS script encodings other than Mac OS Roman are not decoded
- Classic HFS carries no extended attributes, access dates, attribute
  modification dates, POSIX permissions, hard links or compression — these are
  properties of the format, not gaps in the parser, and `Capabilities()`
  reports them

The sections below cover the semantics that matter when this output becomes
evidence. The package documentation repeats them under "Things that are easy to
get wrong", so they are visible from `go doc` too.

## Timestamps

Every `CatalogRecord` carries a `Times` field holding the on-disk MACB set:

```go
rec, err := vol.OpenPath("/etc/hosts")
if err != nil {
	log.Fatal(err)
}

fmt.Println("created:  ", rec.Times.Created)
fmt.Println("modified: ", rec.Times.ContentModified)
fmt.Println("attr mod: ", rec.Times.AttrModified)
fmt.Println("accessed: ", rec.Times.Accessed)
fmt.Println("backup:   ", rec.Times.Backup)
```

Two rules matter when using these values:

- **A zero `time.Time` means the field was unset on disk.** It does not mean
  1904 and it does not mean 1970. Test with `IsZero()` before using a value.
- **Check `Times.Source` before comparing across volumes.** HFS+ and HFSX
  catalog dates are GMT (`TimeSourceHFSPlusGMT`). Classic HFS dates are local
  wall-clock readings with no offset stored anywhere on the volume
  (`TimeSourceHFSLocal`), so they are not absolute instants.

Classic HFS records only creation, modification and backup dates; `Accessed`
and `AttrModified` are always zero there.

Note that the volume-level dates on `VolumeHeader` follow different rules: per
the HFS+ specification `CreateTime` is stored in local time while the other
volume dates are GMT, and unset fields read back as the Unix epoch rather than
a zero time.

## Links

`OpenCNID` resolves a hard link and reports the target inode's metadata — its
size, times and mode — while keeping the link's own name and parent, which is
what `stat` shows and what a listing should say:

```go
rec, err := vol.OpenCNID(cnid)
// rec.Name and rec.ParentCNID are the link's; everything else is the target's.
// rec.Link says which kind it was: LinkHardFile, LinkHardDir or LinkSymbolic.

raw, err := vol.OpenCNIDRaw(cnid) // the stub itself, unresolved
```

- **Directories can be hard links.** Time Machine builds its backups out of
  them. They resolve like file links, so `WalkDirCNID` on one lists the
  target's children. Walking the CNID as it was given would report an empty
  directory — a wrong answer rather than an error.
- **A directory hard link is stored as a file record.** Both kinds are stubs
  pointing into a private folder at the volume root, a different folder for each
  kind, so `Link == LinkHardDir` on a record whose `Type` is a file is correct
  rather than a contradiction. A folder record is never a link stub.
- **A Finder alias is not a hard link.** An ordinary alias to a folder carries
  the same Finder type and creator as a directory hard link; only the link-chain
  flag separates the two. libhfs tests that flag, as the kernel does, and leaves
  aliases unresolved — an alias points at its target through its own contents,
  not through the catalog.
- **`OpenCNIDRaw` is the escape hatch.** When the link itself is the artifact —
  what the directory entry actually holds, or which names share one inode — take
  the raw record: on it `LinkTarget` is the stub's reference number, while on a
  resolved record it is the CNID actually opened.
- **Classic HFS has no hard links at all**, which `Capabilities()` reports.

## API Highlights

Volume-level:

- `Open(r io.ReaderAt) (*Volume, error)`
- `(*Volume).Kind() FileSystemKind`
- `(*Volume).Header() VolumeHeader`
- `(*Volume).GetRootDirectory() (CatalogRecord, error)`
- `(*Volume).OpenPath(path string) (CatalogRecord, error)`
- `(*Volume).OpenCNID(cnid uint32) (CatalogRecord, error)`
- `(*Volume).ReadDir(path string) ([]DirEntry, error)`
- `(*Volume).ReadDirCNID(cnid uint32) ([]DirEntry, error)`
- `(*Volume).WalkDir(path string, cb func(DirEntry) error) error`
- `(*Volume).WalkDirWithOptions(ctx context.Context, path string, opts WalkOptions, cb func(DirEntry) error) error`
- `(*Volume).WalkDirCNIDWithOptions(ctx context.Context, cnid uint32, opts WalkOptions, cb func(DirEntry) error) error`
- `(*Volume).WalkCatalog(cb func(CatalogRecord) error) error`
- `(*Volume).PathForCNID(cnid uint32) (string, error)`
- `(*Volume).WalkPaths(cb func(path string, rec CatalogRecord) error) error`
- `(*Volume).WalkPathsContext(ctx context.Context, cb func(path string, rec CatalogRecord) error) error`
- `(*Volume).WalkPathsWithOptions(ctx context.Context, opts WalkOptions, cb func(path string, rec CatalogRecord) error) error`
- `(*Volume).WalkCatalogWithOptions(ctx context.Context, opts WalkOptions, cb func(CatalogRecord) error) error`
- `(*Volume).PathRecords() ([]PathRecord, error)`
- `(*Volume).GetTimes(cnid uint32) (CatalogTimes, error)`
- `(*Volume).GetTimesByPath(path string) (CatalogTimes, error)`
- `(*Volume).OpenCNIDRaw(cnid uint32) (CatalogRecord, error)`
- `(*Volume).ReadLink(cnid uint32) (string, error)`
- `(*Volume).Capabilities() Capabilities`
- `(*Volume).VolumeIdentifier() (VolumeIdentifier, error)`
- `(*Volume).UUID() (string, error)`
- `(*Volume).IdentityByCNID(cnid uint32) (FileIdentity, error)`
- `(*Volume).IdentityByPath(path string) (FileIdentity, error)`
- `(CatalogRecord).Identity() FileIdentity`
- `(*Volume).Report(opts *ReportOptions) (Report, error)`
- `(*Volume).ReportContext(ctx context.Context, opts *ReportOptions) (Report, error)`
- `(*Volume).SetCacheSize(n int)` / `SetNodeCacheSize(n int)` / `SetMaxAlloc(n int64)`
- `(*Volume).SetTextEncoding(e TextEncoding)`
- `(*Volume).Anomalies() []Anomaly`
- `(*Volume).AnomalyCount() int`

Extended attributes:

- `(*Volume).ListXAttrs(cnid uint32) ([]XAttr, error)`
- `(*Volume).ReadXAttr(cnid uint32, name string) ([]byte, error)`
- `(*Volume).OpenXAttr(cnid uint32, name string) (*File, error)`
- `(*Volume).WalkXAttrs(cb func(XAttr) error) error`
- `(*Volume).WalkXAttrsWithOptions(ctx context.Context, opts WalkOptions, cb func(XAttr) error) error`

Allocation state:

- `(*Volume).BlockAllocated(block uint32) (bool, error)`
- `(*Volume).WalkUnallocated(cb func(start, count uint32) error) error`
- `(*Volume).FreeBlockCount() (uint32, error)`

Block addressing — read "Block addressing and slack" below before using these,
in particular the distinction between `Length` and `Slack`:

- `(*Volume).BaseOffset() int64`
- `(*Volume).BlockOffset(block uint32) (int64, error)`
- `(*Volume).DataForkRanges(cnid uint32) ([]ByteRange, error)`
- `(*Volume).ResourceForkRanges(cnid uint32) ([]ByteRange, error)`
- `(*Volume).XAttrRanges(cnid uint32, name string) ([]ByteRange, error)`
- `(*Volume).ExtentRanges(exts []ExtentDescriptor, logicalSize int64) ([]ByteRange, error)`
- `(*Volume).ResolveDataForkExtents(cnid uint32) ([]ExtentDescriptor, error)`
- `(*Volume).ResolveResourceForkExtents(cnid uint32) ([]ExtentDescriptor, error)`

Deleted-record recovery — read "Deleted-record recovery" below before relying on
these, in particular the caveat about `Overwritten`:

- `(*Volume).RecoverDeleted(opts *RecoveryOptions) ([]DeletedRecord, error)`
- `(*Volume).WalkDeleted(opts *RecoveryOptions, cb func(DeletedRecord) error) error`
- `(*Volume).OpenDeleted(rec DeletedRecord) (*File, error)`

File-level:

- `(*Volume).OpenFileByPath(path string) (*File, error)`
- `(*Volume).OpenFileByCNID(cnid uint32) (*File, error)`
- `(*Volume).OpenResourceForkByPath(path string) (*File, error)`
- `(*Volume).OpenResourceForkByCNID(cnid uint32) (*File, error)`
- `(*File).Read(p []byte) (int, error)`
- `(*File).ReadAt(p []byte, off int64) (int, error)`
- `(*File).ReadAll() ([]byte, error)`

## Block addressing and slack

An `ExtentDescriptor` counts in allocation blocks. A block number is not a byte
offset, and converting one needs both the block size and the volume's base
offset:

```go
ranges, err := vol.DataForkRanges(rec.CNID)
if err != nil {
    log.Fatal(err)
}
for _, r := range ranges {
    buf := make([]byte, r.Length)
    if _, err := image.ReadAt(buf, r.DiskOffset); err != nil {
        log.Fatal(err)
    }
    // r.DiskOffset+r.Length is where this block's file slack begins,
    // and r.Slack is how much of it there is.
}
```

Four things to understand before treating the output as evidence:

- **Block numbers are not byte offsets.** `BaseOffset()` is the image byte
  offset that allocation block 0 maps to. It is zero only for a plain HFS+ or
  HFSX volume at the start of the reader; it is non-zero for classic HFS, for
  any HFS+ volume embedded in an HFS wrapper, and for any volume opened with a
  `Config.BaseOffset`. Getting it wrong is silent — the read succeeds and
  returns some other part of the image.
- **`Length` excludes slack.** It stops at the fork's logical size, so reading
  `Length` bytes at `DiskOffset` never picks up what the previous occupant of
  the block left behind. `Slack` counts the allocated bytes after it, beginning
  at `DiskOffset+Length`, and `AllocatedLength()` is the two together.
- **A compressed file's data fork is empty on disk.** decmpfs keeps the payload
  in an extended attribute or the resource fork, so `DataForkRanges` correctly
  returns nothing while `OpenFileByCNID` returns the decompressed contents.
  Check `CatalogRecord.Compressed`.
- **Recovered records carry stale pointers.** `ExtentRanges` will happily
  convert the fork data on a `DeletedRecord`, but those blocks may since have
  been reallocated — see `DeletedRecord.Overwritten` and "Deleted-record
  recovery" below.

Attribute extents work slightly differently from fork extents: they come from
the attributes tree alone, carried in extension records beside the fork-data
record rather than in the extents-overflow tree, and they are not trimmed
against a block total because an attribute record does not record one.

### Volumes inside a disk image

When the reader is a whole disk image rather than one scoped to the volume, tell
`libhfs` where the volume begins:

```go
vol, err := libhfs.OpenWithConfig(image, libhfs.Config{BaseOffset: partitionStart})
```

Every offset the library then reports — `ByteRange.DiskOffset`, a
`DeletedRecord.ByteOffset` carved from unallocated space, `VolumeSummary.BaseOffset`
— is absolute against `image`, so it can be intersected directly with offsets
from anything else that addresses the same image.

Wrapping the partition in an `io.SectionReader` also reads the volume correctly,
and is the right choice when the volume really is the unit of interest. The
difference is what the reported offsets mean: with a `SectionReader` they are
partition-relative, and nothing at the point of use says so. Comparing those
against whole-image offsets produces a confident wrong answer rather than an
error.

Two cautions:

- **It composes with the derived offset, it does not replace it.** For an image
  holding a partition at byte N containing an HFS wrapper whose embedded HFS+
  volume starts W bytes into the wrapper, set `BaseOffset` to N — the wrapper's
  start, which is all you can see from outside — and `BaseOffset()` reports N+W.
- **`Config.BaseOffset` and `Volume.BaseOffset()` are not the same number.** The
  first says where the volume begins; the second says where its allocation block
  0 begins. On classic HFS they differ by the MDB and the bitmap, so a volume
  opened with `BaseOffset: N` reports `Config().BaseOffset == N` and
  `BaseOffset() == N + drAlBlSt*512`.

A negative offset is rejected at open with `ErrInvalidOffset`; one past the end
of the reader yields `ErrShortRead` naming the offset you supplied rather than
claiming the image is truncated. Leaving it unset behaves exactly as `Open`.

## Catalog walks with paths

`WalkPaths` enumerates the catalog with each record's path, resolving parents
once per directory instead of once per record:

```go
err := vol.WalkPaths(func(path string, rec CatalogRecord) error {
    fmt.Printf("%s\t%d\t%d\n", path, rec.CNID, rec.DataFork.LogicalSize)
    return nil
})
```

- **Order is B-tree key order**, parent CNID then name — not directory order,
  and not parents before children. Do not build a tree by attaching each record
  to a parent already seen; use the path.
- **Thread records are not emitted**, unlike `WalkCatalog`. A thread record is
  path information rather than a thing with a path.
- **Orphans are emitted with an empty path.** A record whose parent chain does
  not reach the root, because a thread record is missing or the chain loops, is
  still reported, and the condition is recorded through `Anomalies()`, or
  reported to `OnSkip` as `orphan` by the walk below. Suppressing those would
  hide exactly the damage worth finding, and inventing a path would be a claim
  the volume does not support. A chain that could not be followed because part
  of the catalog could not be read is not an orphan: the walk stops with a
  `*SkipError`.

## Walks that report what they skip

Every call either returns what the volume holds, or returns an error saying
what it could not read. Nothing is stepped over in silence: a call steps over
damage only when the caller asked it to and supplied a callback that hears
about each thing stepped over. An inventory that silently missed an entry is
worse than none, because the entry it missed reads as a deletion when two
inventories are compared.

The calls without options are strict: `WalkPaths`, `WalkCatalog`,
`CatalogRecords`, `PathRecords`, `ReadDir`, `WalkDir` and their `CNID` and
`Context` forms, `WalkXAttrs`, `WalkDeleted` and `RecoverDeleted`. On a sound
volume they return exactly what they always have. On a damaged one they stop at
the first loss with a `*SkipError` saying what was lost, where and why:

```go
err := vol.WalkPaths(func(path string, rec libhfs.CatalogRecord) error {
	// every live entry, or an error
	return nil
})
var skip *libhfs.SkipError
if errors.As(err, &skip) {
	fmt.Printf("incomplete: %s at %s node %d\n", skip.Reason, skip.At.Tree, skip.At.Node)
}
```

To inventory what can be read from a damaged volume instead, use a form with
options and set `OnSkip`. Each omission is reported to it exactly once, and the
walk carries on:

```go
opts := libhfs.WalkOptions{
	OnSkip: func(path string, at libhfs.SkipLocation, reason libhfs.SkipReason, err error) error {
		fmt.Printf("%s: %s node %d record %d, parents %d..%d %q: %v\n",
			reason, at.Tree, at.Node, at.Record, at.ParentLow, at.ParentHigh, path, err)
		return nil // an error here stops the walk and comes back unchanged
	},
}
err := vol.WalkPathsWithOptions(ctx, opts, cb)
```

The forms with options are `WalkPathsWithOptions`, `WalkCatalogWithOptions`,
`WalkDirWithOptions`, `WalkDirCNIDWithOptions` and `WalkXAttrsWithOptions`, which
take a `WalkOptions`, and `WalkDeleted` and `RecoverDeleted`, whose
`RecoveryOptions` carry the same two fields. Their zero value is strict: with no
`OnSkip` there would be nobody to tell. `StopOnReadError` makes a loss fail the
walk even when `OnSkip` is set, so `OnSkip` hears only about what loses nothing.

| Reason | A loss? | Meaning | In lenient mode |
| --- | --- | --- | --- |
| `read-error` | yes | a node, or an allocation block being carved, could not be read | the node's records are lost; every other leaf is delivered |
| `bad-node` | yes | a node is unusable: wrong type, outside the tree, or a broken offset table | as `read-error` |
| `bad-record` | yes | one record slot is unusable: a bad offset or a key that does not parse; or a record whose path climb met two records under one key | the leaf's other records are delivered |
| `decode-error` | yes | a record's key parsed and its body did not | the leaf's other records are delivered |
| `unnamed` | yes, paths walk and listings | a file or folder with no name, so no path | the leaf's other records are delivered |
| `record-count` | yes | the leaves hold fewer records than the B-tree header counts | reported last, after everything else |
| `revisit` | no | a link names a node already walked | nothing is lost |
| `broken-link` | no | the leaf chain disagrees with the index | nothing is lost; the index recovers the rest |
| `orphan` | no | a file or folder whose parent chain does not reach the root | delivered, with an empty path |

- **What strict promises.** Every live entry in every leaf that the leaf chain
  or the index reaches, and no fewer records than the B-tree header counts, or
  a `*SkipError` for the first loss. A strict walk delivers whole leaves: when
  it stops, every earlier leaf has been delivered and nothing of the faulting
  one. Index faults are found before anything is delivered, and `record-count`
  after everything.
- **`revisit`, `broken-link` and `orphan` never fail a walk**, in either mode.
  The walk reads the index first (about one node in a hundred) and recovers
  every leaf the chain missed; recovered entries arrive after the chain's, out
  of key order. An orphan is delivered with an empty path, because inventing one
  would be a claim the volume does not support. To refuse any inconsistent
  volume, return an error from `OnSkip` for these too. A parent chain that could
  not be followed because part of the catalog could not be read is a loss, not
  an orphan.
- **`SkipLocation` says what a loss can have cost.** `Tree` names the B-tree:
  catalog, extents or attributes, or `NoBTree` for an allocation block read
  while carving, which `Block` then names. `Node` and `Record` locate the fault.
  `Name` and `CNID` are set when the key or the record was read.
  `ParentLow`..`ParentHigh` bracket the leading CNIDs of the keys it can have
  cost: the parent in the catalog, the owning file in the other two trees. One
  CNID for a record whose key parsed, a range for a lost slot or node; zero is
  an open bound. Treat the files under a reported range as uncertain, not as
  deleted.
- **`OnSkip` is per walk.** Nothing accumulates on the `Volume` while it is set,
  so concurrent walks never see each other's skips. When it is nil the walk is
  strict, and a revisit, broken link or orphan is recorded through
  `Anomalies()`.
- **Lookups say "not found" only after a whole search.** `OpenCNID`,
  `OpenPath`, `PathForCNID`, `ReadDir`, the extended-attribute calls, the
  extent and range resolvers and the `Open*` calls return `ErrNotFound` only
  when they searched everything that could have held their target. A search
  that could not read part of that returns a `*SkipError` for it instead.
- **A lookup by name or CNID returns only the one answer.** A name or a CNID
  field is unique only while it is whole, and a record damaged into another's
  answers to it as well. So a lookup reads all of where its target could be,
  not just up to the first match. Two records that answer are an error wrapping
  `ErrCorrupt` that says where both are, and a part it could not read is a
  `*SkipError` even when it found a record elsewhere. A lookup by CNID takes
  the record its thread record names.
- **A tree whose file is only partly mapped.** The catalog and attributes files
  can need overflow extents from the extents tree. When damage there hides one,
  a strict call stops with that fault. A lenient walk reports it, reads the
  nodes the extents it has reach, and reports each node past them as
  `read-error`. A lookup returns the fault, since the part it cannot read could
  hold a second answer. A file the volume records too few extents for, with
  nothing damaged, is refused in both modes.
- **Limits.** A leaf that neither the chain nor the index reaches cannot be
  found by any walk. The header's leaf-record count is the only witness to a
  leaf whose own record count is too low, since that looks exactly like a
  deletion, so only a full walk can notice it, not a lookup. A header damaged in
  its count and in one other field at once can hide entries from every walk.
  A lookup checks that the two keys after the one that ends its search still
  ascend; three damaged keys in a row ahead of its target can still hide that
  target from the lookup, though not from a full walk. A record whose own name
  or CNID is damaged into a value no other record holds answers to that value;
  only its thread record, which a lookup by CNID follows, can contradict it.
  libhfs does not replay
  the journal, so a crash-consistent snapshot taken mid-transaction may disagree
  with its own header count and be refused with `record-count`; none of the 14
  images in the test corpus does.

## Stopping a walk

Every `Walk*` method takes a callback, and returning `ErrStopWalk` from one ends
the walk successfully:

```go
var found libhfs.CatalogRecord
err := vol.WalkCatalog(func(r libhfs.CatalogRecord) error {
    if r.Name == "secrets.txt" {
        found = r
        return libhfs.ErrStopWalk
    }
    return nil
})
```

- **Any other error ends the walk too, and comes back unchanged.** Stopping
  because you found what you wanted and stopping because the image is unreadable
  both leave you with a partial answer; only one of them is a finding about the
  volume.
- **It is matched with `errors.Is`**, so a callback can wrap it to carry a
  reason back out of the traversal.
- **`WalkDeleted` stops early in the expensive sense too.** It runs three scans
  in sequence and a stop skips the ones that have not started, including the
  unallocated scan that reads every free block on the volume.
- libhfs never returns `ErrStopWalk` as a failure of its own.

## Identity across two readings

A CNID is reused once the volume wraps around `NextCatalogID`, so it does not
by itself identify a file between two readings of a volume. `FileIdentity`
pairs it with the creation date:

```go
before := recBefore.Identity()
after := recAfter.Identity()
if before.Comparable() && before.Equal(after) {
    // same file, as far as the volume can say
}
```

- **This is evidence of sameness, not proof.** Anything that can write the
  volume can write both halves.
- **Hard links collapse.** `IdentityByCNID` resolves to the target inode, so
  every path pointing at one file yields one identity. Use `OpenCNIDRaw` with
  `CatalogRecord.Identity()` when the link itself is what is being tracked.
- **Creation dates survive copying.** A file copied with `cp -p` keeps its birth
  date but gains a new CNID, so a non-match is not proof of difference either.
- **Classic HFS dates are not anchored.** When `Source` is `TimeSourceHFSLocal`
  the date is a wall-clock reading with no recorded offset, so it is comparable
  only within readings of the same volume. `Equal` refuses to match across
  clock kinds.

For the volume itself, `VolumeIdentifier()` returns the 64-bit value stored in
the volume header and `UUID()` returns the RFC 4122 string macOS displays. They
are **different values** — the second is an MD5 derivation of the first, not a
reformatting of it — and only the second will match `diskutil` or a system log.

## JSON report

`Report` assembles a JSON-encodable summary. The library does not marshal it;
the caller does.

```go
rep, err := vol.Report(&libhfs.ReportOptions{IncludeFiles: true, MaxFiles: 5000})
if err != nil {
    log.Fatal(err)
}
out, err := json.MarshalIndent(rep, "", "  ")
if err != nil {
    log.Fatal(err)
}
```

- **What it could not read is listed, not fatal.** A report is wanted most from
  a damaged volume, so `Report` does not stop at a fault: `skips` lists each
  thing it could not read, with where it is and why — a name it could not read
  (`volume_name`), part of the catalog the listing stepped over (`files`), or a
  file whose compression state is unknown, listed as the catalog records it
  (`file_compression`). The list is never `null`; an empty one says nothing was
  skipped. `Report` fails only for a nil volume or a cancelled context.

- **Null means absent, not the epoch.** A zero `CatalogTimes` field and a
  clamped volume-header date both encode as `null`. The cost is that a volume
  genuinely created at the Unix epoch reports no creation date — dates before
  1970 are already lost when the header is parsed.
- **The file listing is off by default and bounded when on.** Building it is a
  full catalog walk. `MaxFiles` defaults to `DefaultReportMaxFiles`; a negative
  value is unbounded, and `FilesTruncated` says whether the bound was reached.
- **Block counts are the header's claim, not the bitmap's.** That is what a
  report should quote; `FreeBlockCount()` counts the bits instead, and a
  mismatch between the two is itself a finding.
- **The report projects, it does not extend.** Every field is reachable through
  the ordinary API; the type exists so a tool can emit one document rather than
  assemble one.
- **Keys are snake_case, and the document is versioned.** `schema_version` at
  the root is the schema this document follows; `library_version` is the release
  that wrote it; `generated` is when. Note that `volume.version` is a different
  thing entirely — the volume's on-disk format version — which is why the
  schema one is not simply called `version`. Both spellings changed in v0.3.2 —
  a patch release, but a breaking one for anything parsing these documents, so
  read [CHANGELOG.md](CHANGELOG.md) for the full key mapping before upgrading.
  Schema 2 added `skips`. A schema 1 document could leave a file out with
  nothing to say why, so a consumer that trusts a document to be whole must
  not read a schema 2 document as schema 1.

## Concurrency

A `*Volume` is safe for concurrent use by multiple goroutines. This assumes the
`io.ReaderAt` it was opened with honours the standard contract that parallel
`ReadAt` calls are permitted — `*os.File`, `*bytes.Reader` and
`*io.SectionReader` all do.

A `*File` is **not** safe for concurrent use, because `Read` advances a
per-handle offset. Give each goroutine its own handle, or use `ReadAt`, which
does not touch that offset.

## Caching

Lookups descend the B-tree by key rather than scanning it, and two bounded
caches sit behind that. Both are on by default and both are safe to leave alone.
A lookup by name or CNID reads the whole of the one folder listing its target
can be filed in, not just up to the first match, because it returns a record
only when that record is the one that answers.

- `SetCacheSize(n)` — catalog records, default `DefaultCacheSize` (4096).
- `SetNodeCacheSize(n)` — B-tree nodes, default `DefaultNodeCacheSize` (128).

Pass 0 to either to disable it. Since the volume is read-only, cached data
cannot go stale.

## Damaged Volumes

Keyed descent needs a structurally sound B-tree. When it encounters one that is
not — an unreadable node, an unparseable key, or index keys that disagree with
the leaves they index — it falls back to a full linear walk rather than
returning a wrong or incomplete answer, and records the inconsistency:

```go
entries, err := vol.ReadDir("/")
if err != nil {
	log.Fatal(err)
}

if vol.AnomalyCount() > 0 {
	for _, a := range vol.Anomalies() {
		fmt.Printf("anomaly: %s at %d: %s\n", a.Op, a.Offset, a.Detail)
	}
}
```

A non-zero `AnomalyCount` is a finding about the volume, not merely a
performance note: it means part of the filesystem metadata is inconsistent.

The fallback reads the whole tree the way the walks do, so what it cannot read
it does not step over: a fault that could have hidden the record or the entries
a call wanted makes the call return a `*SkipError`, and only faults among other
records are noted here. Nothing a call lost is recorded only in `Anomalies()`:
it comes back from that call, or is reported to its `OnSkip`. `Anomalies()`
keeps one entry per kind of note for the whole volume and is never reset.

## Deleted-record recovery

Deleting a file on HFS+ removes its catalog record and frees its blocks; it does
not erase anything. Records therefore survive in B-tree node slack, in nodes the
tree has stopped using, and in blocks the volume no longer considers allocated.

```go
recs, err := vol.RecoverDeleted(nil)
if err != nil {
	log.Fatal(err)
}
for _, r := range recs {
	fmt.Printf("%s  source=%v  confidence=%v  overwritten=%v\n",
		r.Record.Name, r.Source, r.Confidence, r.Overwritten)
}
```

Four things to understand before treating the output as evidence:

- **`Overwritten` is the field that matters.** A recovered record's extents are
  stale pointers. If those blocks have since been reallocated, reading them
  returns another file's data, not the deleted one's. It is computed against the
  current allocation bitmap.
- **Not everything found is a deletion.** B-tree inserts leave stale copies of
  records that are still live. Those are filtered out by default; set
  `IncludeStaleCopies` to see them.
- **`Confidence` is advisory triage metadata, never a guarantee.** It grades how
  much of a record was independently corroborated — whether its parent resolves,
  whether its extents fall inside the volume. The default surfaces everything
  with grades attached rather than silently dropping low-confidence findings,
  because for forensic use a discarded record is worse than a graded one.
- **Recovery quality depends on reuse**, which correlates with time since
  deletion and volume pressure — not with anything this library can measure.

Unallocated-block carving is off by default because it reads the entire free
area of the volume; enable it with `RecoveryOptions.ScanUnallocated`. Use
`WalkDeletedContext` if you need to be able to cancel it.

A part of the volume the search could not read is never passed over in
silence. Without `RecoveryOptions.OnSkip` it ends the search with a
`*SkipError`; with it, each such part is reported once and the search goes on.
What a fault costs depends on where it is met. In the catalog it costs that
leaf's slack, and its live records, so a slack copy of one of those is reported
as deleted. In the node map it costs the whole free-node search. At a free node
or an allocation block it costs what that held. While grading, a parent that
could not be looked up counts as not live, and a block whose allocation state
could not be read counts as in use, so `Overwritten` is `true`: the claim that
does not invite trusting the content. Bytes that do not parse as a record are
not a fault; rejecting them is what carving is.

## Testing

The default suite is hermetic and runs against synthetic images:

```bash
go test ./...
```

Synthetic fixtures are built from the same reading of the format as the parser,
so they cannot catch a misreading of it. Point the suite at a real raw image to
run the corpus tier as well:

```bash
LIBHFS_CORPUS_IMAGE=/path/to/image.dd go test ./...
```

Those tests reconcile the catalog walk against the volume header's own file and
folder counts, check keyed lookups against an exhaustive walk for every record,
round-trip every path, and read every file verifying the byte count against the
recorded logical size.

The strict walk's promise is tested by damage rather than by example. The
hermetic suite damages every structural byte of three fixtures in turn, which
takes a few seconds and is skipped under `-short`, and two fuzz targets damage
two bytes at a time:

```bash
go test -run '^$' -fuzz FuzzWalkWithOptions -fuzztime 10m -fuzzminimizetime 10x
go test -run '^$' -fuzz FuzzLookups -fuzztime 10m -fuzzminimizetime 10x
```

Each fails if a strict walk returns nil without an entry the damage did not
touch, or if a lookup answers `ErrNotFound` for a record whose own bytes the
damage did not touch. The fuzz targets that take whole images also fail if a
call with `OnSkip` set returns a loss instead of reporting it. Their inputs are
whole disk images, which Go's fuzzer is slow to minimize, so give them
`-fuzzminimizetime` as above or they spend most of their time minimizing.

The corpus tier also holds every call with options to the rule on real volumes:
their strict and lenient forms must agree with the calls without options and
report nothing.

## Error Handling

libhfs uses standard wrapping semantics so `errors.Is` and `errors.As` work
reliably.

```go
package main

import (
	"errors"
	"fmt"

	"github.com/aoiflux/libhfs"
)

func handlePath(vol *libhfs.Volume) {
	rec, err := vol.OpenPath("/missing/file")
	if err != nil {
		if errors.Is(err, libhfs.ErrNotFound) {
			fmt.Println("not found")
			return
		}

		var skip *libhfs.SkipError
		if errors.As(err, &skip) {
			fmt.Printf("could not look: %s at %s node %d\n", skip.Reason, skip.At.Tree, skip.At.Node)
			return
		}

		var pErr *libhfs.ParseError
		if errors.As(err, &pErr) {
			fmt.Printf("op=%s offset=%d\n", pErr.Op, pErr.Offset)
		}
		return
	}

	_ = rec
}
```

- **`ErrNotFound` means absent.** A lookup returns it only after searching
  everything that could have held its target. One that could not read part of
  that returns a `*SkipError` instead.
- **Two answers are `ErrCorrupt`.** A lookup that finds two records answering
  to one name or CNID returns an error wrapping `ErrCorrupt` that names the
  catalog node and record of each, rather than choosing one.
- **`*SkipError` names what could not be read.** Its `Reason` and `At` say what
  and where, as `OnSkip` would have heard them. It unwraps to the cause, so
  `IsCorrupt` and `errors.Is(err, ErrShortRead)` answer for it as for any other
  error.
- **`ErrMissingExtent` means the bytes exist but the volume lost track of
  them.** A fork whose extents hold less than its logical size returns it where
  the extents end, rather than `io.EOF`, and so do its `*Ranges` calls.

## Platform Notes

Raw volume access usually requires elevated privileges.

Windows:

- Run terminal as Administrator
- Use paths like `\\.\C:` or `\\.\PhysicalDrive0`

macOS:

- Use device paths like `/dev/disk2s1`
- Prefer read-only/forensic-safe workflows

Linux:

- Use block-device paths like `/dev/sda1`
- Prefer read-only/forensic-safe workflows

You can also use disk image files directly on all platforms.

## Examples

- `examples/basic`: open volume, show metadata, list root directory
- `examples/traverse`: recursive traversal and size statistics
- `examples/extract`: extract a file from HFS to local output

Run one example:

```bash
cd examples/basic
go run . <hfs_volume_or_image>
```

## Performance Notes

- Sequential catalog scans use leaf-chain traversal for efficient full walks
- Extent resolution avoids redundant work and trims to logical fork size
- API is designed around `io.ReaderAt` for deterministic random-access reads

## Development

Run checks:

```bash
go test ./...
go vet ./...
```
