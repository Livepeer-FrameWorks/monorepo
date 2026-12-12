package dvrpolicy

// ChapterFailureLedgerInconsistent identifies a source-ledger validation failure
// without asserting that the recorded source bytes have been lost.
const ChapterFailureLedgerInconsistent = "ledger_inconsistent"

// SegmentGapToleranceMs is the largest space between one DVR segment's end
// and the next segment's start that still counts as one continuous timeline:
// playlist-derived segment bounds drift by milliseconds. A larger space is a
// recording gap, such as the seconds between an encoder disconnecting and
// reconnecting to the same recording. Foghorn's ledger settle check waits for
// a segment to fill such a gap; chapter finalization writes it into the
// chapter as an HLS discontinuity and reports chapter_has_gaps.
const SegmentGapToleranceMs = 1000

// LedgerInconsistentError rejects a remux whose ledger cannot describe one
// timeline, such as a segment listed twice. The ledger requires repair or an
// explicit operator decision; replaying the same request cannot fix it.
type LedgerInconsistentError struct {
	Detail string
}

func (e *LedgerInconsistentError) Error() string {
	return "LEDGER_INCONSISTENT: " + e.Detail
}
