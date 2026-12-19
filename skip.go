package libhfs

import "fmt"

// skipMode says what a skipper does with a loss.
type skipMode uint8

const (
	// skipStrict turns a loss into a [*SkipError] that ends the operation.
	skipStrict skipMode = iota

	// skipLenient hands a loss to OnSkip and carries on.
	skipLenient

	// skipCollect keeps the first loss that could have held what a lookup is
	// looking for, and carries on. The lookup returns that loss whether or not
	// it found a record: one not found after such a loss is not proven absent,
	// and one found is not proven the only answer, since what was lost could
	// have been a second record answering to the same name or CNID. See claims.
	skipCollect
)

// skipper is where every fault one operation meets is decided: returned as an
// error, handed to the caller's OnSkip, kept for a lookup, or, for a fault that
// loses nothing while nobody is listening, recorded on the Volume. It belongs
// to one operation and is never shared, which is what keeps concurrent
// operations on one Volume from seeing each other's faults.
type skipper struct {
	v      *Volume
	mode   skipMode
	onSkip func(path string, at SkipLocation, reason SkipReason, err error) error

	// relevant decides whether a fault could have cost the operation an entry.
	// nil means every fault could. One that could not, met only because a
	// damaged index forced a read of the whole tree, loses the operation
	// nothing: it is recorded on the Volume and the operation goes on.
	relevant func(at SkipLocation, reason SkipReason) bool
	first    *SkipError

	// once, when set, drops a fault already reported. Carving meets a catalog
	// fault in its walk and again in each lookup that grades what it recovers,
	// and it is one fault.
	once map[faultKey]struct{}
}

// faultKey is where a fault is and what it is: two reports that agree on it
// are one fault.
type faultKey struct {
	tree   BTree
	node   uint32
	index  bool
	record int
	block  uint32
	reason SkipReason
}

// covers reports whether a fault's bracket of leading CNIDs includes c.
func (at SkipLocation) covers(c uint32) bool {
	return (at.ParentLow == 0 || at.ParentLow <= c) && (at.ParentHigh == 0 || c <= at.ParentHigh)
}

// keyedRelevance is the relevance of an operation after the records filed
// under one leading CNID. A record that was found but did not decode counts
// only when wantName accepts its name; nil accepts every name.
func keyedRelevance(lead uint32, wantName func(string) bool) func(SkipLocation, SkipReason) bool {
	return func(at SkipLocation, reason SkipReason) bool {
		if !at.covers(lead) {
			return false
		}
		return reason != SkipDecodeError || wantName == nil || wantName(at.Name)
	}
}

// newWalkSkipper is the skipper for a walk run with opts. Without OnSkip there
// is nobody to tell about a loss, so stepping over one would be silent: such a
// walk is strict whatever StopOnReadError says.
func newWalkSkipper(v *Volume, opts WalkOptions) *skipper {
	mode := skipLenient
	if opts.StopOnReadError || opts.OnSkip == nil {
		mode = skipStrict
	}
	return &skipper{v: v, mode: mode, onSkip: opts.OnSkip}
}

// newLookupSkipper is the skipper for a lookup. relevant may be nil.
func newLookupSkipper(v *Volume, relevant func(SkipLocation, SkipReason) bool) *skipper {
	return &skipper{v: v, mode: skipCollect, relevant: relevant}
}

// skip reports one fault.
func (s *skipper) skip(path string, at SkipLocation, reason SkipReason, err error) error {
	if s.relevant != nil && !s.relevant(at, reason) {
		s.note(at, reason)
		return nil
	}
	return s.report(path, at, reason, err)
}

// report is skip for a fault that concerns everything the operation could
// want, which relevance cannot rule out: one in the file a tree lives in,
// rather than in the tree, hides keys of every value.
func (s *skipper) report(path string, at SkipLocation, reason SkipReason, err error) error {
	if s.once != nil {
		k := faultKey{at.Tree, at.Node, at.Index, at.Record, at.Block, reason}
		if _, dup := s.once[k]; dup {
			return nil
		}
		s.once[k] = struct{}{}
	}
	if reason.isLoss() {
		switch s.mode {
		case skipStrict:
			return &SkipError{Path: path, At: at, Reason: reason, Err: err}
		case skipCollect:
			if s.first == nil {
				s.first = &SkipError{Path: path, At: at, Reason: reason, Err: err}
			}
			return nil
		}
	}
	if s.onSkip != nil {
		return s.onSkip(path, at, reason, err)
	}
	s.note(at, reason)
	return nil
}

// note records a fault that lost nothing on the Volume, for a caller that set
// no OnSkip. [Volume.Anomalies] de-duplicates on (Op, Detail), so the detail is
// fixed per tree and reason and the list keeps one entry per kind of fault.
func (s *skipper) note(at SkipLocation, reason SkipReason) {
	if reason == SkipOrphan {
		// Recorded as WalkPaths has always recorded it, under the parent the
		// record claims, so that existing readers of the list keep finding it.
		s.v.noteAnomaly(anomalyOpWalkPath, int64(at.ParentLow), anomalyDetailOrphan)
		return
	}
	offset := int64(at.Node)
	if at.Tree == NoBTree {
		offset = int64(at.Block)
	}
	s.v.noteAnomaly(at.Tree.String()+anomalyOpWalkSuffix, offset, skipAnomalyDetail(at.Tree, reason))
}

const (
	// anomalyOpWalkSuffix follows the tree's name in the [Anomaly.Op] a skip is
	// recorded under: "catalog_walk", "extents_walk", "attributes_walk".
	anomalyOpWalkSuffix = "_walk"

	anomalyOpWalkPath   = "walk_path"
	anomalyDetailOrphan = "record's parent chain does not reach the root"
)

// skipAnomalyDetail is the fixed text a fault is recorded under. For the
// catalog it is the text v0.4.0's first cut recorded, word for word.
func skipAnomalyDetail(t BTree, reason SkipReason) string {
	tree := t.String()
	switch reason {
	case SkipReadError:
		if t == NoBTree {
			return "allocation block could not be read and was skipped"
		}
		return tree + " node could not be read and its records were skipped"
	case SkipBadNode:
		return tree + " node is unusable and its records were skipped"
	case SkipBadRecord:
		return tree + " record slot is unusable and was skipped"
	case SkipDecodeError:
		return tree + " record failed to decode and was skipped"
	case SkipUnnamed:
		return tree + " record has no name, so no path, and was skipped"
	case SkipRecordCount:
		return tree + " leaves hold fewer records than the B-tree header counts"
	case SkipRevisit:
		return tree + " B-tree link names a node already walked"
	case SkipBrokenLink:
		return fmt.Sprintf("%[1]s leaf chain disagrees with the %[1]s index", tree)
	case SkipOrphan:
		return anomalyDetailOrphan
	}
	return tree + " fault of kind " + string(reason)
}
