package archive

// LossRange locates a raw sample-region range that the traversal could not
// establish as a fully decoded segment. The range is expressed in archive
// file bytes and is the evidence behind an unconfirmable cadence interval.
//
// Clock is zero when the damaged bytes and the available directory do not
// identify the owning clock; callers can still bracket the range between the
// recovered points surrounding it.
type LossRange struct {
	Clock     uint32 `json:"clock"`
	Offset    int64  `json:"offset"`
	End       int64  `json:"end"`
	Segment   uint64 `json:"segment,omitempty"`
	Stage     string `json:"stage"`
	Detail    string `json:"detail,omitempty"`
	LocatedBy string `json:"located_by,omitempty"`
}

// recordLoss appends a located loss range to the scan result and streams it
// to an optional observer. The observer fires synchronously while the
// traversal is at the damage site, before any segment after the gap is
// emitted.
func (r *Result) recordLoss(opts Options, loss LossRange) {
	r.Losses = append(r.Losses, loss)
	if opts.OnLoss != nil {
		opts.OnLoss(loss)
	}
}
