package libhfs

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"unicode/utf16"
)

// decodeCatalogTimesHFSPlus reads the five HFS+ catalog dates. Both
// HFSPlusCatalogFolder and HFSPlusCatalogFile place them at the same offsets,
// so one decoder serves both. The caller must have already checked that
// payload is at least 88 bytes.
func decodeCatalogTimesHFSPlus(payload []byte) CatalogTimes {
	return CatalogTimes{
		Created:         hfsCatalogTime(be32(payload[catCreateDate : catCreateDate+4])),
		ContentModified: hfsCatalogTime(be32(payload[catContentModDte : catContentModDte+4])),
		AttrModified:    hfsCatalogTime(be32(payload[catAttrModDate : catAttrModDate+4])),
		Accessed:        hfsCatalogTime(be32(payload[catAccessDate : catAccessDate+4])),
		Backup:          hfsCatalogTime(be32(payload[catBackupDate : catBackupDate+4])),
		Source:          TimeSourceHFSPlusGMT,
	}
}

// decodeCatalogTimesHFSFile reads the three dates in a classic HFS CatFilRec:
// filCrDat, filMdDat and filBkDat. Classic HFS records no access or
// attribute-modification date. The caller must have already checked that
// payload is at least 56 bytes.
func decodeCatalogTimesHFSFile(payload []byte) CatalogTimes {
	return CatalogTimes{
		Created:         hfsCatalogTime(be32(payload[hfsFilCreateDate : hfsFilCreateDate+4])),
		ContentModified: hfsCatalogTime(be32(payload[hfsFilModifyDate : hfsFilModifyDate+4])),
		Backup:          hfsCatalogTime(be32(payload[hfsFilBackupDate : hfsFilBackupDate+4])),
		Source:          TimeSourceHFSLocal,
	}
}

// decodeCatalogTimesHFSDir reads the three dates in a classic HFS CatDirRec:
// dirCrDat, dirMdDat and dirBkDat. The caller must have already checked that
// payload is at least 22 bytes.
func decodeCatalogTimesHFSDir(payload []byte) CatalogTimes {
	return CatalogTimes{
		Created:         hfsCatalogTime(be32(payload[hfsDirCreateDate : hfsDirCreateDate+4])),
		ContentModified: hfsCatalogTime(be32(payload[hfsDirModifyDate : hfsDirModifyDate+4])),
		Backup:          hfsCatalogTime(be32(payload[hfsDirBackupDate : hfsDirBackupDate+4])),
		Source:          TimeSourceHFSLocal,
	}
}

func decodeCatalogRecord(key CatalogKey, payload []byte) (CatalogRecord, error) {
	if len(payload) < 2 {
		return CatalogRecord{}, &ParseError{Op: "decode_catalog_record", Offset: 0, Err: ErrCorrupt}
	}

	recType := be16(payload[0:2])
	rec := CatalogRecord{
		Type:       CatalogRecordType(recType),
		ParentCNID: key.ParentCNID,
		Name:       key.NameString(),
	}

	switch recType {
	case catalogRecordFolder:
		if len(payload) < catFolderRecordSize {
			return CatalogRecord{}, &ParseError{Op: "decode_catalog_record", Offset: 0, Err: ErrCorrupt}
		}
		rec.Valence = be32(payload[catValence : catValence+4])
		rec.CNID = be32(payload[catNodeID : catNodeID+4])
		rec.Times = decodeCatalogTimesHFSPlus(payload)
		rec.Perms = parseBSDInfo(payload)
		rec.LinkID = rec.Perms.Special
		// For folders, userInfo is a FndrDirInfo whose first fields are window
		// bounds, not a type/creator pair. They are read into FinderType and
		// FinderCreator for backward compatibility, but the meaningful form for
		// a folder is the raw FinderInfo block.
		rec.FinderType = be32(payload[catFileType : catFileType+4])
		rec.FinderCreator = be32(payload[catFileCreator : catFileCreator+4])
		copy(rec.FinderInfo[:], payload[catFinderBlock:catFinderBlock+catFinderBlockSize])
		// A folder record is never a link stub — not even the stub of a link
		// to a directory, which macOS stores as a file record. classifyLink
		// says why; passing isDir here keeps that rule in one place.
		rec.Link = classifyLink(rec.FinderType, rec.FinderCreator, rec.Perms.FileMode, be16(payload[catFlags:catFlags+2]), true)
		return rec, nil
	case catalogRecordFile:
		// Shorter than HFSPlusCatalogFile means a fork was cut off, and decoding
		// it as zero would describe an empty fork the volume does not hold.
		if len(payload) < catFileRecordSize {
			return CatalogRecord{}, &ParseError{Op: "decode_catalog_record", Offset: int64(len(payload)), Err: ErrCorrupt}
		}
		rec.CNID = be32(payload[catNodeID : catNodeID+4])
		rec.Times = decodeCatalogTimesHFSPlus(payload)
		rec.Perms = parseBSDInfo(payload)
		rec.LinkID = rec.Perms.Special
		rec.FinderType = be32(payload[catFileType : catFileType+4])
		rec.FinderCreator = be32(payload[catFileCreator : catFileCreator+4])
		copy(rec.FinderInfo[:], payload[catFinderBlock:catFinderBlock+catFinderBlockSize])
		rec.Link = classifyLink(rec.FinderType, rec.FinderCreator, rec.Perms.FileMode, be16(payload[catFlags:catFlags+2]), false)
		if rec.Link == LinkHardFile || rec.Link == LinkHardDir {
			// Both kinds keep the link reference in the same union field,
			// HFSPlusBSDInfo.special.iNodeNum, which Apple reads as
			// hl_linkReference for a file link and ca_linkref for either.
			rec.LinkTarget = rec.Perms.Special
		}
		rec.DataFork = parseForkData(payload[catDataFork:catRsrcFork])
		rec.RsrcFork = parseForkData(payload[catRsrcFork:catFileRecordSize])
		return rec, nil
	case catalogRecordFolderThread, catalogRecordFileThread:
		if len(payload) < threadHeaderSize {
			return CatalogRecord{}, &ParseError{Op: "decode_catalog_record", Offset: 0, Err: ErrCorrupt}
		}
		rec.CNID = 0
		rec.ThreadCNID = key.ParentCNID
		rec.ParentCNID = be32(payload[threadParentID : threadParentID+4])
		nameChars := int(be16(payload[threadNameLength : threadNameLength+2]))
		need := threadName + nameChars*utf16CodeUnitSize
		if need > len(payload) {
			return CatalogRecord{}, &ParseError{Op: "decode_catalog_record", Offset: 0, Err: ErrCorrupt}
		}
		u16 := make([]uint16, nameChars)
		for i := range nameChars {
			base := threadName + i*utf16CodeUnitSize
			u16[i] = be16(payload[base : base+utf16CodeUnitSize])
		}
		rec.Name = string(utf16.Decode(u16))
		return rec, nil
	default:
		return CatalogRecord{}, &ParseError{Op: "decode_catalog_record", Offset: 0, Err: ErrCorrupt}
	}
}

func (v *Volume) decodeCatalogRecordHFS(key CatalogKey, payload []byte, blockSize uint32) (CatalogRecord, error) {
	if len(payload) < 1 {
		return CatalogRecord{}, &ParseError{Op: "decode_catalog_record_hfs", Offset: 0, Err: ErrCorrupt}
	}

	rec := CatalogRecord{ParentCNID: key.ParentCNID, Name: v.decodeHFSName(key.NameBytes)}

	// blocksFor converts a physical byte count to allocation blocks, rounding
	// up. Classic HFS records physical sizes in bytes, not blocks.
	blocksFor := func(physicalBytes uint32) uint32 {
		if blockSize == 0 {
			return 0
		}
		return uint32((uint64(physicalBytes) + uint64(blockSize) - 1) / uint64(blockSize))
	}

	switch payload[0] {
	case hfsRecordTypeFolder:
		rec.Type = CatalogRecordFolder
		if len(payload) < hfsDirMinSize {
			return CatalogRecord{}, &ParseError{Op: "decode_catalog_record_hfs", Offset: 0, Err: ErrCorrupt}
		}
		rec.Valence = uint32(be16(payload[hfsDirValence : hfsDirValence+2]))
		rec.CNID = be32(payload[hfsDirDirID : hfsDirDirID+4])
		rec.Times = decodeCatalogTimesHFSDir(payload)
		return rec, nil

	case hfsRecordTypeFile:
		rec.Type = CatalogRecordFile
		if len(payload) < hfsFilMinSize {
			return CatalogRecord{}, &ParseError{Op: "decode_catalog_record_hfs", Offset: 0, Err: ErrCorrupt}
		}
		rec.CNID = be32(payload[hfsFilFileNumber : hfsFilFileNumber+4])
		rec.Times = decodeCatalogTimesHFSFile(payload)
		rec.FinderType = be32(payload[hfsFilFdType : hfsFilFdType+4])
		rec.FinderCreator = be32(payload[hfsFilFdCreator : hfsFilFdCreator+4])

		rec.DataFork.LogicalSize = uint64(be32(payload[hfsFilLogicalSize : hfsFilLogicalSize+4]))
		rec.DataFork.TotalBlocks = blocksFor(be32(payload[hfsFilPhysSize : hfsFilPhysSize+4]))
		dataExtents, err := parseExtentsRecordHFS(payload[hfsFilExtentRec : hfsFilExtentRec+hfsExtentRecordSize])
		if err != nil {
			return CatalogRecord{}, err
		}
		copy(rec.DataFork.Extents[:], dataExtents)

		rec.RsrcFork.LogicalSize = uint64(be32(payload[hfsFilRLogicalLen : hfsFilRLogicalLen+4]))
		rec.RsrcFork.TotalBlocks = blocksFor(be32(payload[hfsFilRPhysLen : hfsFilRPhysLen+4]))
		rsrcExtents, err := parseExtentsRecordHFS(payload[hfsFilRExtentRec : hfsFilRExtentRec+hfsExtentRecordSize])
		if err != nil {
			return CatalogRecord{}, err
		}
		copy(rec.RsrcFork.Extents[:], rsrcExtents)
		return rec, nil
	case hfsRecordTypeFolderThread, hfsRecordTypeFileThread:
		if payload[0] == hfsRecordTypeFolderThread {
			rec.Type = CatalogRecordFolderThread
		} else {
			rec.Type = CatalogRecordFileThread
		}
		if len(payload) < hfsThrMinSize {
			return CatalogRecord{}, &ParseError{Op: "decode_catalog_record_hfs", Offset: 0, Err: ErrCorrupt}
		}
		rec.ThreadCNID = key.ParentCNID
		rec.ParentCNID = be32(payload[hfsThrParID : hfsThrParID+4])
		nameLen := int(payload[hfsThrCName])
		nameAt := hfsThrCName + 1
		if nameAt+nameLen > len(payload) {
			return CatalogRecord{}, &ParseError{Op: "decode_catalog_record_hfs", Offset: 0, Err: ErrCorrupt}
		}
		rec.Name = v.decodeHFSName(payload[nameAt : nameAt+nameLen])
		return rec, nil
	default:
		return CatalogRecord{}, &ParseError{Op: "decode_catalog_record_hfs", Offset: 0, Err: ErrCorrupt}
	}
}

func (v *Volume) decodeCatalogRecord(key CatalogKey, payload []byte) (CatalogRecord, error) {
	if v != nil && v.kind == KindHFS {
		return v.decodeCatalogRecordHFS(key, payload, v.header.BlockSize)
	}
	return decodeCatalogRecord(key, payload)
}

func (r CatalogRecord) hardLinkTargetCNID() uint32 {
	if r.Type != CatalogRecordFile {
		return 0
	}
	if r.Link != LinkHardFile && r.Link != LinkHardDir {
		return 0
	}
	return r.LinkTarget
}

func (v *Volume) CatalogRecords() ([]CatalogRecord, error) {
	recs := make([]CatalogRecord, 0, 64)
	err := v.WalkCatalog(func(r CatalogRecord) error {
		recs = append(recs, r)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return recs, nil
}

// WalkCatalogContext is [Volume.WalkCatalog] with cancellation.
//
// A full catalog walk on a large image reads every leaf node, so a caller that
// cannot wait needs a way out. The context is checked once per record;
// its error is returned.
func (v *Volume) WalkCatalogContext(ctx context.Context, cb func(CatalogRecord) error) error {
	if cb == nil {
		return nil
	}
	return v.WalkCatalogWithOptions(ctx, WalkOptions{}, cb)
}

// WalkCatalog calls cb for every record in the catalog, thread records
// included, in B-tree key order.
//
// On a damaged catalog it stops at the first thing it cannot read and returns
// a [*SkipError], as [Volume.WalkPaths] does. It is
// [Volume.WalkCatalogWithOptions] with zero options.
func (v *Volume) WalkCatalog(cb func(CatalogRecord) error) error {
	if cb == nil {
		return nil
	}
	return v.WalkCatalogWithOptions(context.Background(), WalkOptions{}, cb)
}

func (v *Volume) OpenCNID(cnid uint32) (CatalogRecord, error) {
	rec, err := v.lookupCNIDRaw(cnid)
	if err != nil {
		return CatalogRecord{}, err
	}
	return v.hydrateCatalogRecord(rec)
}

// lookupCNIDRaw finds the catalog record for a CNID without resolving it.
//
// [ErrNotFound] means a search that read everything the record could have been
// in, and did not find it. A search that met a fault where the record could
// have been returns that fault as a [*SkipError] instead: the record is not
// proven absent, and reporting it absent would turn damage into a deletion.
func (v *Volume) lookupCNIDRaw(cnid uint32) (CatalogRecord, error) {
	if v == nil {
		return CatalogRecord{}, &ParseError{Op: "open_cnid", Offset: int64(cnid), Err: ErrCorrupt}
	}
	if rec, ok := v.cacheLookup(cnid); ok {
		return rec, nil
	}

	// Preferred path: resolve the thread record to learn the parent, then scan
	// only that parent's children. Two keyed descents instead of a full scan.
	var threadErr error
	if v.supportsKeyedSearch() {
		rec, err := v.lookupCNIDViaThread(cnid)
		if err == nil {
			v.cacheStore(cnid, rec)
			return rec, nil
		}
		threadErr = err
	}

	rec, err := v.lookupCNIDLinear(cnid)
	if err != nil {
		// The thread's fault names the record's own neighbourhood, where the
		// full scan's first fault can be anywhere in the catalog.
		if threadErr != nil && !errors.Is(threadErr, ErrNotFound) {
			return CatalogRecord{}, threadErr
		}
		return CatalogRecord{}, err
	}
	v.cacheStore(cnid, rec)
	return rec, nil
}

// catalogKeyName decodes a key's name the way the record's own decoder would.
func (v *Volume) catalogKeyName(k CatalogKey) string {
	if v.kind == KindHFS {
		return v.decodeHFSName(k.NameBytes)
	}
	return k.NameString()
}

// decodeLeafRecord decodes one record a lookup or listing met. A record that
// does not decode is reported to sk at its own location, and ok is false.
func (v *Volume) decodeLeafRecord(sk *skipper, path string, ref recordRef, key CatalogKey, payload []byte) (rec CatalogRecord, ok bool, err error) {
	rec, err = v.decodeCatalogRecord(key, payload)
	if err == nil {
		return rec, true, nil
	}
	at := SkipLocation{Node: ref.node, Record: ref.slot, Name: v.catalogKeyName(key),
		ParentLow: key.ParentCNID, ParentHigh: key.ParentCNID}
	return CatalogRecord{}, false, sk.skip(path, at, SkipDecodeError, err)
}

// claims gathers the records a lookup found answering to what it looks for.
//
// A lookup takes its record only from a search that read all it needed to and
// found exactly one. A key, or a CNID field, is unique only while it is whole:
// a record damaged into another's name or CNID answers to it as well as that
// record does, and from the two alone which is the record cannot be told.
// Lookups took the first that answered, and so returned such a record in the
// target's place. The placeholder rule that once chose between two answers by
// their data forks went with it: it guessed where there is nothing to know.
type claims struct {
	what  string // what was looked for, as the error naming two answers says it
	found []claim
}

type claim struct {
	rec CatalogRecord
	ref recordRef
}

// claimsToRefuse is how many answers prove a lookup ambiguous.
const claimsToRefuse = 2

// errTwoAnswers is the cause of a lookup that found two records answering to
// one name or CNID. A walk whose path climb meets it reports bad-record: a
// record that cannot be used because another holds its key, which is neither
// a node that could not be read nor an orphan.
var errTwoAnswers = fmt.Errorf("%w: two records answer to one key", ErrCorrupt)

func (c *claims) add(rec CatalogRecord, ref recordRef) {
	if len(c.found) < claimsToRefuse {
		c.found = append(c.found, claim{rec: rec, ref: ref})
	}
}

// none reports whether the search was whole and nothing answered.
func (c *claims) none(sk *skipper) bool {
	return len(c.found) == 0 && sk.first == nil
}

// sole is the one record that answered, or why there is not one: two that
// answered, as an error wrapping [ErrCorrupt] that says where both are; a loss
// sk kept, which could have been the record or a second answer to it; or
// [ErrNotFound] after a whole search that found none.
func (c *claims) sole(sk *skipper) (CatalogRecord, error) {
	switch {
	case len(c.found) >= claimsToRefuse:
		a, b := c.found[0].ref, c.found[1].ref
		return CatalogRecord{}, fmt.Errorf("libhfs: catalog node %d record %d and node %d record %d both answer to %s: %w",
			a.node, a.slot, b.node, b.slot, c.what, errTwoAnswers)
	case sk.first != nil:
		return CatalogRecord{}, sk.first
	case len(c.found) == 1:
		return c.found[0].rec, nil
	}
	return CatalogRecord{}, ErrNotFound
}

// isFileOrFolder reports whether a record is one a path or CNID can name.
func isFileOrFolder(r CatalogRecord) bool {
	return r.Type == CatalogRecordFolder || r.Type == CatalogRecordFile
}

// lookupCNIDViaThread resolves a CNID through its thread record. Volumes
// written by macOS always carry thread records for both files and folders;
// when one is missing or damaged the caller falls back to a linear scan.
//
// The thread names the record's key, so the record is the one filed under
// that name in that parent that carries the CNID. A sibling whose CNID field
// was damaged into this one claims the CNID but is not what the thread names.
func (v *Volume) lookupCNIDViaThread(cnid uint32) (CatalogRecord, error) {
	thr, err := v.findThreadRecord(cnid)
	if err != nil {
		return CatalogRecord{}, err
	}

	named := func(name string) bool { return name == thr.Name }
	sk := newLookupSkipper(v, keyedRelevance(thr.ParentCNID, named))
	c := claims{what: fmt.Sprintf("CNID %d", cnid)}
	err = v.walkCatalogChildren(context.Background(), thr.ParentCNID, sk, func(ref recordRef, key CatalogKey, payload []byte) error {
		if !named(v.catalogKeyName(key)) {
			return nil
		}
		r, ok, err := v.decodeLeafRecord(sk, "", ref, key, payload)
		if ok && r.CNID == cnid && isFileOrFolder(r) {
			c.add(r, ref)
		}
		return err
	})
	if err != nil {
		return CatalogRecord{}, err
	}
	return c.sole(sk)
}

// lookupCNIDLinear scans the whole catalog for a CNID. The key does not carry
// a record's own CNID, so any record anywhere that could not be read could
// have been this one, or a second claim to it: every loss counts, and the scan
// goes on past the first record that claims the CNID.
func (v *Volume) lookupCNIDLinear(cnid uint32) (CatalogRecord, error) {
	sk := newLookupSkipper(v, nil)
	src, err := v.catalogLeaves(context.Background(), sk)
	if err != nil {
		return CatalogRecord{}, err
	}
	c := claims{what: fmt.Sprintf("CNID %d", cnid)}
	err = src.run(func(n uint32, recs []leafRecord[CatalogKey]) error {
		for _, e := range recs {
			ref := recordRef{node: n, slot: e.slot}
			r, ok, err := v.decodeLeafRecord(sk, "", ref, e.key, e.payload)
			if err != nil {
				return err
			}
			if ok && r.CNID == cnid && isFileOrFolder(r) {
				c.add(r, ref)
			}
		}
		return nil
	})
	if err != nil {
		return CatalogRecord{}, err
	}
	return c.sole(sk)
}

// resolveHardLinkRecord replaces a hard-link stub with the inode it names.
//
// Resolution is a single hop, and deliberately so. It matches Apple's
// cat_resolvelink, which performs one B-tree search and returns; an inode is
// never itself a link, so there is no chain to walk. A cycle cannot arise even
// on a deliberately malformed volume: the record handed back always carries
// LinkTarget equal to its own CNID, which is the "nothing further to follow"
// condition tested at the top. An inode that claims to be a link is therefore
// returned as it stands rather than followed — the conservative answer, and
// the one an examiner can reason about, since following it would report one
// file's content under another file's name.
//
// A loop with a visited set stood here until 2026-09-13. It could not execute
// its second iteration for the reason above, so its cycle-detection branch was
// unreachable and untestable; TestHardLinkInodeClaimingToBeALink pins the
// behaviour that made it redundant.
func (v *Volume) resolveHardLinkRecord(rec CatalogRecord) (CatalogRecord, error) {
	targetCNID := rec.hardLinkTargetCNID()
	if targetCNID == 0 || targetCNID == rec.CNID {
		return rec, nil
	}

	target, err := v.lookupHardLinkInode(targetCNID, rec.Link)
	if err != nil {
		return CatalogRecord{}, err
	}

	// The resolved record reports the target's content under the link's
	// identity. The link facts are carried across rather than discarded, so a
	// caller can still tell this was reached through a hard link and how many
	// links share the inode — on the inode, the BSD special field is the link
	// count, for a directory inode exactly as for a file one.
	target.Name = rec.Name
	target.ParentCNID = rec.ParentCNID
	target.Link = rec.Link
	// The inode's own CNID, which is normally the same number as the stub's
	// iNodeNum but is not guaranteed to be — see lookupHardLinkInode. The raw
	// iNodeNum stays available as Perms.Special and LinkID.
	target.LinkTarget = target.CNID
	target.LinkCount = target.Perms.Special
	return target, nil
}

// lookupHardLinkInode finds the inode a hard-link stub names.
//
// HFS+ does not store the target's CNID in the stub. It stores an "indirect
// node number", and the inode itself lives in the volume's private metadata
// directory under the name "iNode<number>" — resolution is by name, not by
// CNID. Apple's hfs_makelink normally assigns that number from the file's own
// c_fileid, and renaming the file into the private directory preserves its
// CNID, so the two are usually equal:
//
//	indnodeno = cp->c_fileid;
//	MAKE_INODE_NAME(inodename, sizeof(inodename), indnodeno);
//
// Usually, but not always. When that name already exists the loop retries with
// a separate counter (`indnodeno = cur_link_id++`), and from then on the number
// in the stub is not the inode's CNID at all. Treating it as one then resolves
// to whatever unrelated record happens to hold that CNID, or to nothing.
//
// So the name lookup is authoritative and the CNID is the fallback, which also
// keeps volumes whose private directory is missing working as they did before.
// The fallback is for a name that is cleanly absent only. A private directory
// that could not be searched returns its fault: resolving by CNID then could
// report an unrelated record's content under the link's name.
func (v *Volume) lookupHardLinkInode(iNodeNum uint32, kind LinkKind) (CatalogRecord, error) {
	rec, ok, err := v.findInodeByName(iNodeNum, kind)
	if err != nil {
		return CatalogRecord{}, err
	}
	if ok {
		return rec, nil
	}
	return v.lookupCNIDRaw(iNodeNum)
}

// findInodeByName looks for "iNode<n>" inside the private metadata directory.
// findInodeByName looks an inode up the way the kernel does: by name, in the
// private store that matches the kind of link asking for it.
//
// The two stores are separate directories with separate naming schemes, and a
// number valid in one means nothing in the other — "dir_555" and "iNode555"
// are different objects. Apple's cat_resolvelink picks between them on the
// same boolean this switches on:
//
//	if (isdirlink) {
//	        MAKE_DIRINODE_NAME(inodename, sizeof(inodename), (unsigned int)linkref);
//	        parentcnid = hfsmp->hfs_private_desc[DIR_HARDLINKS].cd_cnid;
//	} else {
//	        MAKE_INODE_NAME(inodename, sizeof(inodename), (unsigned int)linkref);
//	        parentcnid = hfsmp->hfs_private_desc[FILE_HARDLINKS].cd_cnid;
//	}
//
// A directory inode is a folder record and a file inode is a file record, so
// the record type is checked as well: a name match of the wrong type is a
// collision, not the target.
//
// ok false with a nil error means the name is cleanly absent, or there is no
// private directory to look in.
func (v *Volume) findInodeByName(iNodeNum uint32, kind LinkKind) (rec CatalogRecord, ok bool, err error) {
	store := storeFileLinks
	prefix := inodeNamePrefix
	wantType := CatalogRecordFile
	if kind == LinkHardDir {
		store = storeDirLinks
		prefix = dirInodeNamePrefix
		wantType = CatalogRecordFolder
	}

	parent, haveStore, err := v.privateDirCNID(store)
	if err != nil || !haveStore {
		return CatalogRecord{}, false, err
	}

	want := prefix + strconv.FormatUint(uint64(iNodeNum), 10)
	sk := newLookupSkipper(v, keyedRelevance(parent, func(name string) bool { return name == want }))
	c := claims{what: fmt.Sprintf("inode name %q", want)}
	err = v.walkCatalogChildren(context.Background(), parent, sk, func(ref recordRef, key CatalogKey, payload []byte) error {
		if v.catalogKeyName(key) != want {
			return nil
		}
		r, decoded, err := v.decodeLeafRecord(sk, "", ref, key, payload)
		if decoded && r.Type == wantType {
			c.add(r, ref)
		}
		return err
	})
	if err != nil {
		return CatalogRecord{}, false, err
	}
	if c.none(sk) {
		return CatalogRecord{}, false, nil
	}
	rec, err = c.sole(sk)
	if err != nil {
		return CatalogRecord{}, false, err
	}
	return rec, true, nil
}

// hardLinkStore names one of the two private directories HFS+ keeps at the
// volume root: one for file inodes, one for directory inodes.
type hardLinkStore uint8

const (
	// storeFileLinks is HFSPLUSMETADATAFOLDER, whose name begins with four
	// NUL characters so that it cannot be typed.
	storeFileLinks hardLinkStore = iota

	// storeDirLinks is HFSPLUS_DIR_METADATA_FOLDER. It exists only on volumes
	// that have carried a directory hard link — in practice, Time Machine
	// destinations.
	storeDirLinks

	numHardLinkStores
)

// name is the store's name as Apple writes it.
func (s hardLinkStore) name() string {
	if s == storeDirLinks {
		return dirLinkDirName
	}
	return privateDataDirName
}

// privateDirCNID finds one of the two hard-link stores in the volume root.
//
// Both results are cached, including the negative one: a volume with many
// hard links — a Time Machine backup is the normal case — would otherwise
// rescan the root for every one of them, and a volume with no directory links
// at all would rescan it for every file link that misses. A search that failed
// is not cached, because it proved nothing either way. The lock is dropped
// before walking, so at worst two callers race and both do the search; holding
// it across walkCatalogChildren would deadlock against the node cache.
func (v *Volume) privateDirCNID(store hardLinkStore) (uint32, bool, error) {
	v.mu.RLock()
	c := v.privDirs[store]
	v.mu.RUnlock()
	if c.looked {
		return c.cnid, c.found, nil
	}

	cnid, found, err := v.findPrivateDir(store)
	if err != nil {
		return 0, false, err
	}

	v.mu.Lock()
	v.privDirs[store] = privDirCache{cnid: cnid, found: found, looked: true}
	v.mu.Unlock()
	return cnid, found, nil
}

// isPrivateDirName reports whether a root entry's name is the given store's.
//
// Both names contain "HFS+ Private", so the file store has to be identified by
// what it is *not*: the directory store's name contains the file store's
// substring, but not the other way round. isSystemFile keys off the same
// substring, which is why neither directory is reported as user content.
func isPrivateDirName(store hardLinkStore, name string) bool {
	isDirStore := strings.Contains(name, dirLinkDirNameSub)
	if store == storeDirLinks {
		return isDirStore
	}
	return !isDirStore && strings.Contains(name, privateDataDirNameSub)
}

// findPrivateDir scans the volume root for one store.
//
// The folder with the store's exact name is the store. Any root folder whose
// name contains the store's text answers too, and the first of those used to
// be taken: on HFS+ the store's leading NULs fold to 0xFFFF and sort after
// every other name, so a folder of the user's named, say, "HFS+ Private notes"
// came first, and hard links resolved into it. A folder that only contains the
// text is the store only when no folder has the exact name, as on a volume
// whose writer spelled the name differently, and only when it is the one.
func (v *Volume) findPrivateDir(store hardLinkStore) (cnid uint32, ok bool, err error) {
	matches := func(name string) bool { return isPrivateDirName(store, name) }
	sk := newLookupSkipper(v, keyedRelevance(rootFolderCNID, matches))
	exact := claims{what: fmt.Sprintf("the hard-link store name %q", store.name())}
	loose := claims{what: fmt.Sprintf("a name like the hard-link store's, %q", store.name())}
	err = v.walkCatalogChildren(context.Background(), rootFolderCNID, sk, func(ref recordRef, key CatalogKey, payload []byte) error {
		name := v.catalogKeyName(key)
		if !matches(name) {
			return nil
		}
		r, decoded, err := v.decodeLeafRecord(sk, "", ref, key, payload)
		switch {
		case !decoded || r.Type != CatalogRecordFolder:
		case name == store.name():
			exact.add(r, ref)
		default:
			loose.add(r, ref)
		}
		return err
	})
	if err != nil {
		return 0, false, err
	}
	c := &exact
	if len(exact.found) == 0 {
		c = &loose
	}
	if c.none(sk) {
		return 0, false, nil
	}
	rec, err := c.sole(sk)
	if err != nil {
		return 0, false, err
	}
	return rec.CNID, true, nil
}

func (v *Volume) hydrateCatalogRecord(rec CatalogRecord) (CatalogRecord, error) {
	resolved, err := v.resolveHardLinkRecord(rec)
	if err != nil {
		return CatalogRecord{}, err
	}
	return v.hydrateCompressedRecord(resolved)
}

// GetTimes returns the MACB timestamp set for a catalog node.
//
// Check CatalogTimes.Source before comparing values across volumes, and test
// individual fields with IsZero: a zero time means the field was unset on
// disk, not that the event happened at the epoch.
//
// For a hard link this reports the target inode's timestamps, matching the
// resolution OpenCNID performs.
func (v *Volume) GetTimes(cnid uint32) (CatalogTimes, error) {
	rec, err := v.OpenCNID(cnid)
	if err != nil {
		return CatalogTimes{}, err
	}
	return rec.Times, nil
}

// GetTimesByPath returns the MACB timestamp set for a path. See GetTimes for
// the caveats that apply to the returned values.
func (v *Volume) GetTimesByPath(path string) (CatalogTimes, error) {
	rec, err := v.OpenPath(path)
	if err != nil {
		return CatalogTimes{}, err
	}
	return rec.Times, nil
}

func (v *Volume) GetRootDirectory() (CatalogRecord, error) {
	return v.OpenCNID(rootFolderCNID)
}

func (v *Volume) OpenPath(path string) (CatalogRecord, error) {
	cmp, err := v.catalogNameComparer()
	if err != nil {
		return CatalogRecord{}, err
	}

	if path == "" || path == "/" {
		return v.GetRootDirectory()
	}
	parts := splitPath(path)
	if len(parts) == 0 {
		return v.GetRootDirectory()
	}

	cur, err := v.GetRootDirectory()
	if err != nil {
		return CatalogRecord{}, err
	}

	for _, p := range parts {
		next, err := v.findChild(cur.CNID, p, cmp)
		if err != nil {
			return CatalogRecord{}, err
		}
		cur = next
	}
	return cur, nil
}

// findChild finds the file or folder filed under name in parent.
//
// It reads the parent's whole run of children rather than stopping at the
// first name that matches, because a name is unique only while it is whole:
// see claims. Names are matched with cmp instead of by keyed lookup, so the
// volume's collation never has to be reproduced here — see compareCatalogKeys.
func (v *Volume) findChild(parent uint32, name string, cmp func(a, b string) bool) (CatalogRecord, error) {
	named := func(n string) bool { return cmp(n, name) }
	sk := newLookupSkipper(v, keyedRelevance(parent, named))
	c := claims{what: fmt.Sprintf("name %q in folder %d", name, parent)}
	err := v.walkCatalogChildren(context.Background(), parent, sk, func(ref recordRef, key CatalogKey, payload []byte) error {
		if !named(v.catalogKeyName(key)) {
			return nil
		}
		r, ok, err := v.decodeLeafRecord(sk, "", ref, key, payload)
		if ok && isFileOrFolder(r) {
			c.add(r, ref)
		}
		return err
	})
	if err != nil {
		return CatalogRecord{}, err
	}
	rec, err := c.sole(sk)
	if err != nil {
		return CatalogRecord{}, err
	}
	return v.hydrateCatalogRecord(rec)
}

func (v *Volume) catalogNameComparer() (func(a, b string) bool, error) {
	// Every by-path accessor asks for a comparer before it resolves anything,
	// so this is where the whole path family meets a nil receiver.
	if v == nil {
		return nil, &ParseError{Op: "open_path", Offset: 0, Err: ErrCorrupt}
	}
	if v.kind == KindHFS {
		return func(a, b string) bool {
			return strings.EqualFold(a, b)
		}, nil
	}
	if v.caseSensitive {
		return func(a, b string) bool {
			return a == b
		}, nil
	}
	// HFS+ (and HFSX case-insensitive) use Apple's FastUnicodeCompare table.
	return func(a, b string) bool {
		return hfsUnicodeEqual(a, b)
	}, nil
}

func (v *Volume) ReadDir(path string) ([]DirEntry, error) {
	rec, err := v.OpenPath(path)
	if err != nil {
		return nil, err
	}
	return v.ReadDirCNID(rec.CNID)
}

func (v *Volume) ReadDirCNID(cnid uint32) ([]DirEntry, error) {
	out := make([]DirEntry, 0, 16)
	err := v.WalkDirCNID(cnid, func(ent DirEntry) error {
		out = append(out, ent)
		return nil
	})
	if err != nil {
		return nil, err
	}
	seen := make(map[DirEntry]struct{}, len(out))
	dedup := out[:0]
	for _, ent := range out {
		if _, ok := seen[ent]; ok {
			continue
		}
		seen[ent] = struct{}{}
		dedup = append(dedup, ent)
	}
	out = dedup
	sort.Slice(out, func(i, j int) bool {
		if strings.EqualFold(out[i].Name, out[j].Name) {
			return out[i].CNID < out[j].CNID
		}
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	return out, nil
}

// WalkDir invokes cb for each entry of the directory at path. It is
// [Volume.WalkDirWithOptions] with zero options: on a damaged catalog it stops
// at the first thing it cannot read and returns a [*SkipError].
func (v *Volume) WalkDir(path string, cb func(DirEntry) error) error {
	return v.WalkDirWithOptions(context.Background(), path, WalkOptions{}, cb)
}

// WalkDirWithOptions is [Volume.WalkDirCNIDWithOptions] for the directory at
// path. Skips name the lost entry's path when its key's name could be read.
func (v *Volume) WalkDirWithOptions(ctx context.Context, path string, opts WalkOptions, cb func(DirEntry) error) error {
	rec, err := v.OpenPath(path)
	if err != nil {
		return err
	}
	dir := "/" + strings.Join(splitPath(path), "/")
	return v.walkDir(ctx, rec.CNID, dir, opts, cb)
}

// WalkDirCNID invokes cb for each entry of the directory with this CNID. It is
// [Volume.WalkDirCNIDWithOptions] with zero options.
//
// A directory hard link is followed: the listing is the target directory's,
// because OpenCNID resolves the stub and the children are then read from the
// resolved CNID rather than the one passed in. Reading them from the stub
// instead would report an empty directory, since a link stub has no children
// of its own — a silent wrong answer where the pre-resolution behaviour was at
// least an honest ErrNotDir. Use OpenCNIDRaw to see the stub itself.
func (v *Volume) WalkDirCNID(cnid uint32, cb func(DirEntry) error) error {
	return v.WalkDirCNIDWithOptions(context.Background(), cnid, WalkOptions{}, cb)
}

// WalkDirCNIDWithOptions lists the directory with this CNID with the
// guarantees of opts, as [WalkOptions] describes them for the catalog walks.
//
// The listing reads the directory's run of records by keyed descent. When
// descent cannot complete, it reads the whole catalog instead, and the entries
// descent delivered are not delivered again. Only faults that can have cost
// this directory an entry are skipped or returned: one elsewhere in the
// catalog, met only because of that full read, is recorded through
// [Volume.Anomalies] instead.
//
// A record that does not decode, a child with no name ([SkipUnnamed]), and a
// child whose hard link cannot be resolved are each reported at the child's
// own location. Entries before a fault have been delivered when a strict
// listing stops; in lenient mode the rest of the listing is delivered.
func (v *Volume) WalkDirCNIDWithOptions(ctx context.Context, cnid uint32, opts WalkOptions, cb func(DirEntry) error) error {
	return v.walkDir(ctx, cnid, "", opts, cb)
}

// walkDir lists one directory. dir is its path for reporting skips, or "".
func (v *Volume) walkDir(ctx context.Context, cnid uint32, dir string, opts WalkOptions, cb func(DirEntry) error) error {
	rec, err := v.OpenCNID(cnid)
	if err != nil {
		return err
	}
	if !rec.IsDirectory() {
		return ErrNotDir
	}
	if cb == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	parent := rec.CNID
	sk := newWalkSkipper(v, opts)
	sk.relevant = keyedRelevance(parent, nil)
	pathOf := func(name string) string {
		if dir == "" || name == "" {
			return ""
		}
		return strings.TrimSuffix(dir, "/") + "/" + name
	}

	err = v.walkCatalogChildren(ctx, parent, sk, func(ref recordRef, key CatalogKey, payload []byte) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		r, ok, err := v.decodeLeafRecord(sk, pathOf(v.catalogKeyName(key)), ref, key, payload)
		if !ok {
			return err
		}
		if r.ParentCNID != parent {
			return nil
		}
		if r.Type != CatalogRecordFolder && r.Type != CatalogRecordFile {
			return nil
		}
		at := SkipLocation{Node: ref.node, Record: ref.slot, Name: r.Name, CNID: r.CNID, ParentLow: parent, ParentHigh: parent}
		if r.Name == "" {
			if r.CNID == parent {
				// The directory's own record, filed where its thread belongs.
				// A directory is never one of its own entries, so nothing is
				// lost; WalkPaths treats the root's the same way.
				return nil
			}
			return sk.skip("", at, SkipUnnamed, fmt.Errorf("libhfs: catalog record for CNID %d has no name: %w", r.CNID, ErrCorrupt))
		}
		// Only the link is resolved. A DirEntry carries nothing decmpfs
		// decides, so a damaged compression attribute must not cost the
		// listing an entry.
		resolved, err := v.resolveHardLinkRecord(r)
		if err != nil {
			// The child is lost to the listing, not the record at fault, which
			// can be anywhere: it is reported where the child is, carrying
			// where the fault was.
			var se *SkipError
			if !errors.As(err, &se) {
				return err
			}
			return sk.skip(pathOf(r.Name), at, se.Reason, se)
		}
		return cb(DirEntry{
			Name:        r.Name,
			CNID:        resolved.CNID,
			Type:        resolved.Type,
			IsDirectory: resolved.IsDirectory(),
			IsSystem:    isSystemFile(r.Name),
		})
	})
	return endWalk(err)
}

// isSystemFile reports whether a catalog name is filesystem metadata rather
// than user data.
//
// The leading-NUL check matters most. Apple names the hard-link and directory-
// link stores "\x00\x00\x00\x00HFS+ Private Data" and
// "\x00\x00\x00\x00HFS+ Private Directory Data\r", using NULs and a trailing
// carriage return specifically so the names cannot be typed. Matching only on a
// "HFS+" or "." prefix misses them entirely, which left the private-data
// directory reported as ordinary user content — confirmed on the corpus image,
// where it appears in the root listing.
func isSystemFile(name string) bool {
	if name == "" {
		return false
	}
	if name[0] == 0x00 || name[0] == '$' {
		return true
	}
	if strings.Contains(name, privateDataDirNameSub) {
		return true
	}
	if strings.HasPrefix(name, ".HFS") {
		return true
	}
	// Journal files live in the root of a journaled volume.
	return name == ".journal" || name == ".journal_info_block"
}

func splitPath(p string) []string {
	parts := strings.Split(strings.TrimSpace(p), "/")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if part == "" || part == "." {
			continue
		}
		out = append(out, part)
	}
	return out
}

// PathForCNID returns the full path of a catalog node, resolved by climbing
// thread records to the root.
//
// The record must exist: a CNID with no catalog record reports [ErrNotFound]
// rather than an empty path. A parent chain that loops reports [ErrCorrupt],
// which on a damaged volume is a finding rather than merely a failed lookup.
//
// Each call climbs the whole chain. To resolve paths for the entire catalog,
// use [Volume.WalkPaths], which shares the work across records instead of
// repeating it per record.
func (v *Volume) PathForCNID(cnid uint32) (string, error) {
	if cnid == rootFolderCNID {
		return "/", nil
	}

	if _, err := v.OpenCNID(cnid); err != nil {
		return "", err
	}

	return v.pathUp(cnid, nil)
}

func (v *Volume) findThreadRecord(targetCNID uint32) (CatalogRecord, error) {
	// A thread record is keyed on (ownCNID, ""), so it sits at the head of the
	// run of records whose key parent is the target CNID, and a record with any
	// other name that does not decode cannot have been it. A second record
	// under that key would sit beside it, among the names that sort first under
	// any collation, the empty ones; so once a thread is found the search reads
	// on only while names stay empty, and a folder's listing is not read to
	// find its thread.
	sk := newLookupSkipper(v, keyedRelevance(targetCNID, func(name string) bool { return name == "" }))
	c := claims{what: fmt.Sprintf("the thread of CNID %d", targetCNID)}
	err := v.walkCatalogChildren(context.Background(), targetCNID, sk, func(ref recordRef, key CatalogKey, payload []byte) error {
		if len(c.found) > 0 && v.catalogKeyName(key) != "" {
			return ErrStopWalk
		}
		r, ok, err := v.decodeLeafRecord(sk, "", ref, key, payload)
		if ok && (r.Type == CatalogRecordFolderThread || r.Type == CatalogRecordFileThread) && r.ThreadCNID == targetCNID {
			c.add(r, ref)
		}
		return err
	})
	if err != nil && !errors.Is(err, ErrStopWalk) {
		return CatalogRecord{}, err
	}
	return c.sole(sk)
}
