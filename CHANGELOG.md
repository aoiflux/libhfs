# Changelog

All notable changes to libhfs are recorded here. While the module is pre-1.0,
any release — patch included — may break compatibility, so read the **Breaking**
section of every entry between the version you are on and the one you are moving
to. Nothing in a version number here is a compatibility promise; the Breaking
sections are.

## v0.4.0

Catalog walks that cannot lose part of a volume without saying so. Additive:
every existing signature stays, and a sound volume walks exactly as it did.

### Breaking

None.

### Added

- **`Volume.WalkPathsWithOptions`** and **`Volume.WalkCatalogWithOptions`**,
  the two full catalog walks with a `WalkOptions` argument, together with
  `WalkOptions`, `SkipReason`, `SkipLocation` and `SkipError`. The names follow
  libfat and libxfat (`StopOnReadError`, `OnSkip`, `SkipReason`). The second
  argument of `OnSkip` is a `SkipLocation`: a B-tree node, a record slot, the
  name and CNID when they were read, and a range of parent CNIDs, because what
  an HFS walk loses is a node or a record, not a directory entry.

  With `StopOnReadError` set, a walk either delivers every live entry held by
  any leaf the catalog's leaf chain or index reaches, and no fewer records than
  the B-tree header counts, or it returns a `*SkipError` naming the node,
  record slot, reason and underlying error of the first loss. It delivers whole
  leaves: every earlier leaf has been delivered, and nothing of the faulting
  one. Without `StopOnReadError`, each loss is stepped over and reported to
  `OnSkip` exactly once, with the entry's path when known, its location, a
  typed `SkipReason`, and the underlying error as an `error`; the faulting
  leaf's other records are still delivered. Returning an error from `OnSkip`
  stops the walk, and the error is returned unchanged. `revisit` and
  `broken-link` lose nothing, because the walk recovers every leaf the chain
  missed through the index, so they reach `OnSkip` in both modes and never fail
  a walk. `OnSkip` is per walk, and nothing accumulates on the `Volume` while it
  is set.

  The loss reasons are `read-error`, `bad-node`, `bad-record`, `decode-error`,
  `unnamed` (paths walk only) and `record-count`. The tolerable reasons are
  `revisit` and `broken-link`.

### Changed

- `WalkPaths` and `WalkCatalog` return what they always returned, but no longer
  step over leaf-chain damage without a trace. On classic HFS this also covers
  the lookup fallback, which walks the same chain. Each kind of loss below is now
  recorded through `Anomalies()` under the op `catalog_walk`, with the node
  number as its offset: an unusable record-offset table, a dropped record slot,
  an unparseable key, a cycle, and a node in the leaf chain that is not a leaf.
  Before, these left nothing at all. The anomaly list keeps its
  de-duplication, so it says which kinds of damage the volume has shown, not
  how much was lost.

### Fixed

Each finding is fixed in the walks with options. The legacy walks keep their
results, so the fix for a caller is to move to the new walks.

- **HFS-1.** A catalog record that failed to decode was skipped, leaving one
  de-duplicated anomaly however many records failed. It is now reported per
  record as `decode-error`, with its leaf, slot, name, parent and path.
- **HFS-2.** Three silent losses in the leaf-chain scan, plus a missing node
  type check. An invalid record-offset table dropped the whole leaf
  (`bad-node`). A slot with an impossible offset, or a key that does not parse,
  dropped the record (`bad-record`). A ForwardLink cycle ended the walk early
  and returned nil (`revisit`, and the rest is recovered through the index). A
  link to a node that is not a leaf was read as one (`broken-link`, or
  `bad-node` for a leaf the index names).
- **HFS-3.** An unreadable leaf aborted the walk, and a lenient walk could not
  get past it. It is now `read-error`, and the leaves after it are recovered
  through the index.
- **HFS-4.** `WalkPaths` dropped a file or folder record whose key has an empty
  name, without even an anomaly. The paths walk reports it as `unnamed`.
- **HFS-5.** A leaf chain that ended early, or jumped over a leaf, returned nil
  with the rest of the catalog missing. The index now recovers those leaves
  (`broken-link`).
- **HFS-6.** A leaf whose record count is too low hides its last records as
  free space, exactly as a deletion would. The header's leaf-record count now
  catches it (`record-count`). On the 14 corpus images the two counts agree
  exactly.

### Known issues

- **HFS-7.** `WalkDirCNID` can deliver a directory's entries twice when keyed
  descent degrades part-way through a listing. `ReadDirCNID` de-duplicates;
  the walk does not.
- **HFS-8.** On HFS+, the tree-walk fallback that lookups use when keyed
  descent fails silently drops the subtree under an unparseable index record.
  The README no longer claims that fallback results remain correct.
- **HFS-9.** `WalkXAttrs` has the HFS-2 losses on the attributes B-tree, and
  also drops records too short to parse.
- **HFS-10.** `OpenCNID`'s `ErrNotFound` is not proof that a CNID is absent: its
  linear fallback skips damaged records silently.
- The header's leaf-record count is the only witness to a leaf whose own count
  is too low. A header damaged in its count and in one other field at once,
  such as its node size, can therefore hide entries from every walk. The fuzzer
  found one such pair, and it is kept as a regression input.
- libhfs does not replay the journal. A crash-consistent snapshot taken in the
  middle of a transaction may disagree with its own header count, and a strict
  walk would then refuse it with `record-count`.

## v0.3.2

Two breaking changes to the JSON report's wire format, shipped together so
consumers absorb one break rather than two, and one additive open-time option.

### Breaking — JSON keys are now snake_case

Every JSON tag in the package was camelCase; all 25 are now snake_case, which is
what the other five libraries in this family already use. A consumer parsing
libhfs reports must rename these keys. Nothing else about the documents changed:
no field was added, removed, retyped, or given a different meaning.

| type | old key | new key |
| --- | --- | --- |
| `Report` | `anomalyTotal` | `anomaly_total` |
| `Report` | `filesTruncated` | `files_truncated` |
| `VolumeSummary` | `baseOffset` | `base_offset` |
| `VolumeSummary` | `blockSize` | `block_size` |
| `VolumeSummary` | `totalBlocks` | `total_blocks` |
| `VolumeSummary` | `freeBlocks` | `free_blocks` |
| `VolumeSummary` | `totalBytes` | `total_bytes` |
| `VolumeSummary` | `freeBytes` | `free_bytes` |
| `VolumeSummary` | `fileCount` | `file_count` |
| `VolumeSummary` | `folderCount` | `folder_count` |
| `VolumeSummary` | `nextCatalogID` | `next_catalog_id` |
| `FileSummary` | `parentCNID` | `parent_cnid` |
| `FileSummary` | `resourceSize` | `resource_size` |
| `FileSummary` | `compressionType` | `compression_type` |
| `FileSummary` | `linkTarget` | `link_target` |
| `FileSummary` | `finderInfo` | `finder_info` |
| `TimeSummary` | `contentModified` | `content_modified` |
| `TimeSummary` | `attrModified` | `attr_modified` |
| `Capabilities` | `extendedAttributes` | `extended_attributes` |
| `Capabilities` | `hardLinks` | `hard_links` |
| `Capabilities` | `accessTimes` | `access_times` |
| `Capabilities` | `attrModTimes` | `attr_mod_times` |
| `Capabilities` | `posixPermissions` | `posix_permissions` |
| `Capabilities` | `caseSensitive` | `case_sensitive` |
| `Capabilities` | `unicodeNames` | `unicode_names` |

`Anomaly`'s keys (`op`, `offset`, `detail`) were already single words and did not
change.

### Breaking — the report's two version fields are now distinguishable

`Report.Version` and `VolumeSummary.Version` are unrelated facts one level apart
in the same document — the report's schema version and the volume's on-disk
format version — and both were serialised as `version`. A consumer reading the
JSON had no way to tell which was which.

| type | old | new |
| --- | --- | --- |
| `Report` | `Version int` / `version` | `SchemaVersion int` / `schema_version` |
| `VolumeSummary` | `Version uint16` / `version` | unchanged |

The `ReportVersion` constant keeps its name and its value of `1`; only the field
that carries it was renamed.

### Added

- **`Config.BaseOffset`** — the byte of the reader at which the volume begins,
  for callers whose reader is a whole disk image rather than one scoped to a
  partition. Every offset the package reports then stays absolute against that
  image. The alternative, an `io.SectionReader` over the partition, also reads
  the volume correctly but makes every reported offset partition-relative with
  nothing at the point of use to say so.

  It **adds to** the offset `Open` derives rather than replacing it. For an
  image holding a partition at byte N containing an HFS wrapper whose embedded
  HFS+ volume starts W bytes in, set it to N and `Volume.BaseOffset()` reports
  N+W. Note that `Config.BaseOffset` and `Volume.BaseOffset()` are named alike
  for consistency with this library's siblings but are not the same quantity:
  the first says where the volume begins, the second where its allocation block
  0 begins, and on classic HFS they differ by the MDB and the bitmap.

  A negative value is rejected at open with `ErrInvalidOffset`; one past the end
  of the reader yields `ErrShortRead` naming the supplied offset. The zero value
  reproduces the previous behaviour exactly, so existing callers are unaffected.

- **`Report.LibraryVersion`** / `library_version` — the release of this package
  that produced the document, from the new exported `LibraryVersion` constant.
  It is maintained by hand and bumped with the tag.

### Fixed

- A `ParseError` raised while parsing an **embedded** HFS+ volume header
  reported offset 1024 even though the read that fetched those bytes went to
  `embeddedOffset+1024`. Errors from the open path now name an offset the caller
  can seek to.
- `Volume.BlockOffset`'s overflow guard converted the base offset to `uint64`,
  so a negative one wrapped and the guard never fired, returning a garbage
  offset rather than an error. It now rejects a negative base offset explicitly.
  Unreachable before this release, since the base offset was always derived.

## v0.3.1

### Breaking

- Renamed the package clause from `hfs` to `libhfs`, matching the module path
  and the other five libraries in this family.

### Added

- `ErrStopWalk`, exported and honoured by every `Walk` method.
- HFS+ hard-link resolution by iNode name, including directory links, and
  Finder aliases no longer misclassified as links.
- `Volume.VolumeName`; `IsCorrupt` widened.
- Nil-receiver guards on every exported method.

### Fixed

- Classic HFS file paths resolved without a thread record, which classic HFS
  files do not have.
- Classic HFS MDB volume counts and thread-record decoding, both of which were
  read at the wrong offsets.
- Range end overflow, compressed-file reporting, and the bitmap byte count.

## v0.3.0

### Added

- Physical addressing: `Volume.BaseOffset`, `ByteRange`,
  `Volume.DataForkRanges`, `Volume.ResourceForkRanges`, `Volume.XAttrRanges`.
- Path-resolving walks: `Volume.WalkPaths`, `Volume.WalkPathsContext`.
- Identity: `FileIdentity` with `Equal`, `Comparable`, `IdentityByCNID`,
  `IdentityByPath`, and `CatalogRecord.Identity`.
- `Volume.UUID` and the JSON `Report`.

### Fixed

- The classic HFS volume bitmap was read at a double-counted offset.
