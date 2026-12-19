# Changelog

All notable changes to libhfs are recorded here. While the module is pre-1.0,
any release — patch included — may break compatibility, so read the **Breaking**
section of every entry between the version you are on and the one you are moving
to. Nothing in a version number here is a compatibility promise; the Breaking
sections are.

## v0.4.0

No call loses part of a volume without saying so. Every call either returns
what the volume holds or returns an error saying what it could not read, and
it steps over damage only when the caller asked it to and supplied a callback
that hears about each skip. A sound volume reads exactly as it did in v0.3.2,
except for names holding characters outside the Basic Multilingual Plane, which
v0.3.2 decoded wrongly (HFS-14), and hard links on a volume with a root folder
whose name contains "HFS+ Private", which v0.3.2 could resolve into that folder
(HFS-32). On the 14 corpus images every read call
returns byte-for-byte what v0.3.2 returned: walks, listings, lookups, extents,
ranges, file content, attributes, carving and the report.

The contract. A strict call, which is any call without `OnSkip` and any call
with `StopOnReadError`, either delivers every live entry in every leaf that the
leaf chain or the index reaches, and no fewer records than the B-tree header
counts, or returns a `*SkipError` naming the tree, node, record slot, typed
reason and underlying error of the first loss. It never steps over something,
cuts a listing short or stops early and still returns nil. A strict walk
delivers whole leaves: when it stops, every earlier leaf has been delivered and
nothing of the faulting one. A lenient call, which is one with `OnSkip` set,
steps over each loss and reports it to `OnSkip` exactly once, with the entry's
path when known, its location, a `SkipReason` and the underlying error as an
`error` value, and delivers the faulting leaf's other records. Returning an
error from `OnSkip` stops the call, and the error is returned unchanged.
`revisit`, `broken-link` and `orphan` lose nothing, so they reach `OnSkip` in
both modes and never fail a call. `OnSkip` is per call: nothing accumulates on
the `Volume` while it is set. A lookup returns `ErrNotFound` only after a whole
search, and a record only when it is the one record that answers.

### Breaking

No exported name was removed or retyped; every break is in behaviour, and all
but the first two are on damaged volumes only.

- **Names outside the Basic Multilingual Plane decode correctly (HFS-14).** A
  character stored as a UTF-16 surrogate pair, such as an emoji, came back as
  two U+FFFD, and `OpenPath` of the real name failed. Names and paths on such
  volumes change.
- **Hard links resolve into Apple's store, not a look-alike (HFS-32).** A root
  folder whose name contains "HFS+ Private" could be taken for the store, and
  hard links resolved to files of the same name in it. They now resolve into the
  folder with Apple's exact name.
- **The calls without options are strict.** `WalkPaths`, `WalkCatalog`,
  `CatalogRecords`, `PathRecords`, `ReadDir`, `WalkDir` and their `CNID` and
  `Context` forms, `WalkXAttrs`, `WalkDeleted` and `RecoverDeleted` stepped over
  damage and returned nil. They now stop at the first loss with a `*SkipError`.
  To read what can be read, use the form with options and set `OnSkip`.
- **`WalkOptions{}` is strict.** The zero value was lenient, with each skip
  recorded only in the de-duplicated `Anomalies()` list. Without `OnSkip` every
  walk is now strict, and `StopOnReadError` matters only when `OnSkip` is set.
- **Lookups return `ErrNotFound` only after a whole search.** `OpenCNID`,
  `OpenCNIDRaw`, `OpenPath`, `PathForCNID`, `GetTimes*`, `Identity*`,
  `ListXAttrs`, `GetXAttr`, `ReadXAttr`, `OpenXAttr`, `Resolve*ForkExtents`, the
  `*Ranges` calls, the `Open*` calls and `ReadLink` return a `*SkipError` where
  they returned `ErrNotFound` after a search that could not read part of the
  volume.
- **A lookup by name or CNID returns only the one answer (HFS-29).** It took
  the first record that answered, preferring one with a data fork to an empty
  one. Two records that answer now return an error wrapping `ErrCorrupt` that
  says where both are, and a search that could not read part of where a second
  answer could lie returns that loss even when it found one.
- **A fork shorter than its size is an error.** Where a fork's extents end
  before its logical size, `ReadAt`, `Read` and `ReadAll` return
  `ErrMissingExtent` instead of `io.EOF` and a short file, and its `*Ranges`
  call returns `ErrMissingExtent` instead of no ranges.
- **Compression damage is an error.** A malformed or non-inline decmpfs
  attribute, a file flagged compressed with no usable attribute, a codec that
  returns other than the declared size, zlib output that is short or long or
  fails its checksum, and a resource fork with an invalid data offset each
  return an error wrapping `ErrCorrupt`, keeping the codec's own error. They read
  as an uncompressed and often empty file, or as a truncated one, or panicked.
- **A file record shorter than 248 bytes is an error.** It decoded with zeroed
  forks.
- **`Open` refuses two volumes it misread.** An HFS wrapper that announces an
  embedded HFS+ volume but gives no extent for it returns `ErrMissingExtent`; it
  opened as classic HFS. An HFSX volume whose catalog header cannot be read
  fails to open; it opened, and reported case-insensitive names.
- **Carving says what it could not search.** `WalkDeleted` and
  `RecoverDeleted` return a `*SkipError` for an unreadable node, node map or
  block, where they stopped early with nil or passed it over. A block whose
  allocation state cannot be read while grading makes `Overwritten` `true`,
  where it was `false`.
- **Report schema 2.** `ReportVersion` is 2 and `Report` gains `skips`. A
  schema 1 document could leave a file out with nothing to say why, so do not
  read schema 2 as schema 1. `Report` now fails only for a nil volume or a
  cancelled context: what it cannot read, it lists.

### Added

- **Calls with options.** `WalkPathsWithOptions`, `WalkCatalogWithOptions`,
  `WalkDirWithOptions`, `WalkDirCNIDWithOptions` and `WalkXAttrsWithOptions`
  take a `WalkOptions`, and `RecoveryOptions` gains the same `StopOnReadError`
  and `OnSkip` fields. The names follow libfat and libxfat. The second argument
  of `OnSkip` is a `SkipLocation` rather than a directory entry, because what an
  HFS walk loses is a node or a record.
- **`SkipReason`**, with the losses `read-error`, `bad-node`, `bad-record`,
  `decode-error`, `unnamed` and `record-count`, and `revisit`, `broken-link` and
  `orphan`, which lose nothing.
- **`SkipLocation`**, with the tree (`BTree`: `CatalogBTree`, `ExtentsBTree`,
  `AttributesBTree`, or `NoBTree` for an allocation block, which `Block` names),
  node, index flag, record slot, name, CNID and the range of parent CNIDs a
  fault can have cost; and **`SkipError`**, which carries the same and unwraps
  to its cause.
- **`Report.Skips`**, with `SkipSummary` and the sources `SkipSourceVolumeName`,
  `SkipSourceFiles` and `SkipSourceFileCompression`.

### Changed

- `Anomalies()` no longer stands in for a loss. What a call lost comes back
  from that call or goes to its `OnSkip`. The list keeps notes that lose
  nothing: a revisit, broken link or orphan met with no `OnSkip`, a keyed
  search that fell back to a full read, and a fault that full read met among
  other records.
- `Capabilities` reads HFSX case sensitivity once, at `Open`, instead of
  re-reading the catalog header on every call.

### Fixed

HFS-1 to HFS-6 were found in v0.3.2's catalog walks. HFS-7 to HFS-23 were found
by auditing the rest of the library for the same pattern. HFS-24 to HFS-27,
HFS-29 and HFS-34 were found by fuzzing: lookups against a reference listing,
and whole damaged images. HFS-30, HFS-32 and HFS-33 were found in the code
HFS-29 led to. Every one was first reproduced, by a test that failed on the
unfixed code or, for HFS-23, by staticcheck. HFS-28 and HFS-31 were faults in
this release's own work, fixed before it shipped, and are not listed.

- **HFS-1.** A catalog record that failed to decode was skipped, leaving one
  de-duplicated anomaly however many records failed. It is `decode-error`, per
  record, with its leaf, slot, name, parent and path.
- **HFS-2.** The leaf-chain scan dropped a whole leaf with an invalid
  record-offset table (`bad-node`), dropped a record with an impossible slot or
  a key that does not parse (`bad-record`), ended at a ForwardLink cycle and
  returned nil (`revisit`, the rest recovered through the index), and read a
  linked node that is not a leaf as one (`broken-link`).
- **HFS-3.** An unreadable leaf aborted the walk, and nothing could continue
  past it. It is `read-error`, and the leaves after it are recovered through
  the index.
- **HFS-4.** `WalkPaths` dropped a file or folder whose key has an empty name,
  without even an anomaly. It is `unnamed`.
- **HFS-5.** A leaf chain that ended early, or jumped over a leaf, returned nil
  with the rest of the catalog missing. The index recovers those leaves
  (`broken-link`).
- **HFS-6.** A leaf whose record count is too low hides its last records as
  free space, exactly as a deletion would. The header's leaf-record count
  catches it (`record-count`).
- **HFS-7.** `WalkDirCNID` delivered a directory's entries twice when keyed
  descent failed part-way through a listing.
- **HFS-8.** The full-tree fallback that lookups use when keyed descent fails
  dropped the subtree under an index record it could not parse, and records it
  could not parse, in silence. Lookups now fall back to the walks' own reader.
- **HFS-9.** The attributes B-tree had the HFS-2 losses, and listing a file's
  attributes dropped records that were short or of an unknown kind. `ReadXAttr`
  truncated an inline value longer than its record, and a nil volume or a
  truncated record read as `ErrNotFound`.
- **HFS-10.** `OpenCNID`, `OpenPath` and `PathForCNID` returned `ErrNotFound`
  after a search that had stepped over an unreadable leaf or a record that did
  not decode.
- **HFS-11.** The B-tree node map was misread: its read error was discarded, a
  missing or short map called every node in use, and map nodes past the header
  were never read, so free-node carving and free-leaf checks saw the wrong
  nodes.
- **HFS-12.** When a parent's thread record could not be read, `WalkPaths`
  delivered the record as an orphan with an empty path and only an anomaly, and
  the lookup's own read error became `ErrNotFound`. It is a loss at the record's
  location; a genuine orphan is `orphan`.
- **HFS-13.** A leaf chain that reached a readable leaf a complete index does
  not name delivered it with no report and no check of the node map
  (`broken-link`; not delivered if the map says the node is free).
- **HFS-14.** `NameString` decoded UTF-16 one code unit at a time, so a
  character outside the Basic Multilingual Plane became two U+FFFD. This one
  affects sound volumes.
- **HFS-15.** Hard-link resolution turned a private directory it could not read
  into "no private directory", cached that, and fell back to resolving by CNID,
  which can land on an unrelated record.
- **HFS-16.** Both extents-overflow walks stepped over damage in silence, and
  an overflow record that did not decode surfaced as `ErrMissingExtent` for a
  fork that is whole on disk.
- **HFS-17.** Carving ended the slack scan at an unreadable node and returned
  nil, disabled free-node carving when the node map could not be read, passed
  over unreadable blocks, and built its set of live records with a walk that
  stepped over damage, so a live record it missed was reported as deleted.
  Grading turned a failed parent lookup or bitmap read into "parent not live"
  and "not overwritten", and its extent bounds check could wrap around.
- **HFS-18.** decmpfs: a malformed attribute read as "not compressed", so the
  file read as zero bytes; the compressed flag was not checked; a codec's short
  output was accepted and an over-long count panicked; zlib output was truncated
  or unchecked; the codec's own error was replaced; and an invalid data offset
  fell back to 0x100. (A wrong zlib checksum already failed in v0.3.2; that test
  is a guard.)
- **HFS-19.** A file record shorter than 248 bytes decoded with its forks
  zeroed.
- **HFS-20.** `File.ReadAt` returned `io.EOF` where the extents ended before the
  file, `ReadAll` accepted the short buffer, and the `*Ranges` calls returned no
  ranges for a fork with a size but no extents.
- **HFS-21.** An HFS wrapper announcing an embedded HFS+ volume with a zero
  extent opened as classic HFS.
- **HFS-22.** `Report` dropped the errors from reading the volume name and
  listed files through a walk that stepped over damage. `Capabilities`
  re-read the catalog header on every call and reported an HFSX volume as
  case-insensitive when the read failed.
- **HFS-23.** staticcheck: five unused constants, now used where literals stood,
  an invisible control character in a test literal, and a README example that
  ignored an error.
- **HFS-24.** Keyed descent answered "not found" on a damaged tree: a header
  whose root or leaf count was zeroed read as an empty tree, and a leaf chain
  cut short or skipping a leaf, a leaf whose record count was zeroed, and an
  index node retyped as a leaf went unnoticed. Descent now checks each node's
  height against its type and its parent, the leaf chain's back links, empty
  leaves and where the chain ends, and falls back to a full read when any
  check fails.
- **HFS-25.** A keyed search stops at the first key past its target, so one
  damaged byte that made an earlier key sort past the target made `OpenPath`
  answer `ErrNotFound`, and `WalkDirCNID` list none of a directory's nine
  undamaged files, with no error. A search now checks that the two keys after
  the one that ends it still ascend.
- **HFS-26.** Descent took a root moved onto a leaf whose record count was
  zeroed for an empty tree's root, scanned on past it, and `OpenPath` called
  every record that leaf held absent. An empty leaf at the root now passes only
  in a tree whose header counts no records.
- **HFS-27.** When the catalog or attributes file needed an overflow extent
  that a damaged extents tree hid, the whole tree was refused: every walk,
  lenient ones included, returned an error before reading anything, and every
  lookup failed. A strict walk still stops on that fault. A lenient one reports
  it to `OnSkip` and reads the nodes the extents it has reach. A lookup still
  returns the fault, as HFS-29 requires.
- **HFS-29.** A lookup took the first record that answered to its name or CNID.
  A record damaged into another's name, or into its CNID, answers as well as
  that record does, so `OpenCNID`, `OpenPath`, `PathForCNID` and hard-link
  resolution returned it in the record's place, with no error. A lookup by CNID
  now takes the record its thread names. Every lookup by name or CNID reads all
  it needs to and returns a record only when it is the one answer.
- **HFS-30.** A keyed search took any key outside its run for the end of the
  run. A damaged key filed under an earlier parent ended it there, and the keys
  after it ascended, so HFS-25's check passed: `OpenPath` answered
  `ErrNotFound`, and `WalkDirCNID` listed none of the folder's other nine files,
  with no error. A key that sorts back now sends the search to a full read.
- **HFS-32.** The hard-link store was the first root folder whose name
  contained "HFS+ Private". On HFS+ the store's leading NULs sort after every
  other name, so on a sound volume with a root folder of the user's named, say,
  "HFS+ Private notes", hard links resolved into that folder. The folder with
  Apple's exact name is now the store. A folder whose name only contains the
  text is taken only when none has the exact name, and only when it is the one.
  This one affects sound volumes.
- **HFS-33.** Descent follows the last index key at or below its target, so it
  passed over a record under the target key at the end of the leaf before. A
  thread record damaged into a folder's key, first in its leaf, was taken for
  the folder's own, and `PathForCNID` returned a path that is not on the
  volume, with no error. When the leaf descent lands on starts with the target
  key, the leaf before must now end below it, or the search falls back to a
  full read, where HFS-29 refuses the two threads. A walk reports such a record
  as `bad-record`.
- **HFS-34.** Descent checked only that the leaf it landed on starts at or
  before its target. A root moved onto a later leaf whose first key was damaged
  to sort first, or an index entry sent to such a leaf, passed that check, and
  the scan from there called every record in the leaves before it absent: the
  root folder listed no entries, `ReadDirCNID` listed six of a folder's nine
  files, and `OpenPath` and `PathForCNID` answered `ErrNotFound`, all with no
  error. A header whose root and first leaf were both moved onto a later leaf
  did the same. The leaf before the landing must now end below the target, and
  a leaf the header calls the first must name no leaf before it, or the search
  falls back to a full read. Most keyed searches read one more node for it.

### Known issues

- A leaf that neither the leaf chain nor the index reaches cannot be found by
  any call.
- The header's leaf-record count is the only witness to a leaf whose own count
  is too low, so only a full walk can notice it, not a lookup. A header damaged
  in its count and in one other field at once, such as its node size, can hide
  entries from every walk. The fuzzer found one such pair, kept as a regression
  input.
- A lookup checks two keys past the one that ends its search, so three damaged
  keys in a row ahead of its target can hide the target from the lookup, though
  not from a full walk.
- A record whose own name or CNID is damaged into a value no other record holds
  answers to that value. Nothing outside the record contradicts it, apart from
  its thread record, which a lookup by CNID follows.
- libhfs does not replay the journal. A crash-consistent snapshot taken in the
  middle of a transaction may disagree with its own header count, and a strict
  walk then refuses it with `record-count`. None of the 14 corpus images does.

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
