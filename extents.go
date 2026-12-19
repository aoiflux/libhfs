package libhfs

func parseExtentsRecord(payload []byte) ([]ExtentDescriptor, error) {
	const extRecSize = 8 * 8
	if len(payload) < extRecSize {
		return nil, &ParseError{Op: "parse_extents_record", Offset: 0, Err: ErrCorrupt}
	}

	extents := make([]ExtentDescriptor, 0, 8)
	for i := 0; i < 8; i++ {
		base := i * 8
		e := ExtentDescriptor{
			StartBlock: be32(payload[base : base+4]),
			BlockCount: be32(payload[base+4 : base+8]),
		}
		if e.StartBlock == 0 && e.BlockCount == 0 {
			break
		}
		extents = append(extents, e)
	}
	return extents, nil
}

func parseExtentsRecordHFS(payload []byte) ([]ExtentDescriptor, error) {
	const extRecSize = 3 * 4
	if len(payload) < extRecSize {
		return nil, &ParseError{Op: "parse_extents_record_hfs", Offset: 0, Err: ErrCorrupt}
	}

	extents := make([]ExtentDescriptor, 0, 3)
	for i := 0; i < 3; i++ {
		base := i * 4
		e := ExtentDescriptor{
			StartBlock: uint32(be16(payload[base : base+2])),
			BlockCount: uint32(be16(payload[base+2 : base+4])),
		}
		if e.StartBlock == 0 && e.BlockCount == 0 {
			break
		}
		extents = append(extents, e)
	}
	return extents, nil
}

func (v *Volume) parseExtentsRecordByKind(payload []byte) ([]ExtentDescriptor, error) {
	if v != nil && v.kind == KindHFS {
		return parseExtentsRecordHFS(payload)
	}
	return parseExtentsRecord(payload)
}

func compactExtents(input []ExtentDescriptor) []ExtentDescriptor {
	out := make([]ExtentDescriptor, 0, len(input))
	for _, e := range input {
		if e.StartBlock == 0 && e.BlockCount == 0 {
			break
		}
		if e.BlockCount == 0 {
			continue
		}
		out = append(out, e)
	}
	return out
}

func extentBlockCount(exts []ExtentDescriptor) uint32 {
	var total uint32
	for _, e := range exts {
		total += e.BlockCount
	}
	return total
}

func trimExtentsToBlocks(exts []ExtentDescriptor, blocks uint32) []ExtentDescriptor {
	if blocks == 0 {
		return nil
	}
	out := make([]ExtentDescriptor, 0, len(exts))
	var seen uint32
	for _, e := range exts {
		if seen >= blocks {
			break
		}
		need := blocks - seen
		if e.BlockCount <= need {
			out = append(out, e)
			seen += e.BlockCount
			continue
		}
		out = append(out, ExtentDescriptor{StartBlock: e.StartBlock, BlockCount: need})
		seen += need
		break
	}
	return out
}

func (v *Volume) ResolveDataForkExtents(cnid uint32) ([]ExtentDescriptor, error) {
	return v.resolveForkExtents(cnid, false)
}

func (v *Volume) ResolveResourceForkExtents(cnid uint32) ([]ExtentDescriptor, error) {
	return v.resolveForkExtents(cnid, true)
}

func (v *Volume) resolveForkExtents(cnid uint32, resource bool) ([]ExtentDescriptor, error) {
	rec, err := v.OpenCNID(cnid)
	if err != nil {
		return nil, err
	}

	fork := rec.DataFork
	forkType := extentKeyTypeData
	if resource {
		fork = rec.RsrcFork
		forkType = extentKeyTypeRsrc
	}
	return v.resolveForkExtentsFromFork(cnid, fork, forkType)
}

func (v *Volume) resolveForkExtentsFromFork(cnid uint32, fork ForkData, forkType uint8) ([]ExtentDescriptor, error) {
	exts, err := v.resolveForkExtentsPrefix(cnid, fork, forkType)
	if err != nil {
		return nil, err
	}
	return exts, nil
}

// resolveForkExtentsPrefix resolves a fork's extents. When it cannot resolve
// them all, it returns why together with the extents it did resolve that map
// the fork's first blocks with no gap, for a reader that reports the fault and
// reads on as far as those reach.
func (v *Volume) resolveForkExtentsPrefix(cnid uint32, fork ForkData, forkType uint8) ([]ExtentDescriptor, error) {
	out := compactExtents(fork.Extents[:])
	if fork.TotalBlocks == 0 {
		return out, nil
	}

	covered := extentBlockCount(out)
	if covered >= fork.TotalBlocks {
		return trimExtentsToBlocks(out, fork.TotalBlocks), nil
	}

	// A fault counts when it can have cost this file a record. If the extents
	// found then fall short, the fault is what is returned: ErrMissingExtent
	// would say the volume lacks a record that it may hold but could not read.
	sk := newLookupSkipper(v, keyedRelevance(cnid, nil))
	overflow := make(map[uint32][]ExtentDescriptor)
	err := v.walkExtentsForFork(cnid, forkType, sk, func(ref recordRef, key ExtentsKey, payload []byte) error {
		extents, err := v.parseExtentsRecordByKind(payload)
		if err != nil {
			at := SkipLocation{Tree: ExtentsBTree, Node: ref.node, Record: ref.slot, ParentLow: cnid, ParentHigh: cnid}
			return sk.skip("", at, SkipDecodeError, err)
		}
		overflow[key.StartBlock] = compactExtents(extents)
		return nil
	})
	if err != nil {
		return out, err
	}

	for covered < fork.TotalBlocks {
		next, ok := overflow[covered]
		if !ok || len(next) == 0 {
			if sk.first != nil {
				return out, sk.first
			}
			return out, &ParseError{Op: "resolve_fork_extents", Offset: int64(cnid), Err: ErrMissingExtent}
		}
		grown := append(out, next...)
		if extentBlockCount(grown) <= covered {
			return out, &ParseError{Op: "resolve_fork_extents", Offset: int64(cnid), Err: ErrCorrupt}
		}
		out, covered = grown, extentBlockCount(grown)
	}

	out = trimExtentsToBlocks(out, fork.TotalBlocks)
	return out, nil
}
