package mpd

import (
	"fmt"

	"github.com/barkimedes/go-deepcopy"
)

// AbsoluteStart returns the absolute start time of a Period in seconds, i.e.
// the period's start relative to the MPD's availabilityStartTime.
//
// The MPD must have an availabilityStartTime, since the absolute start is not
// defined without it. In that case ErrASTRequired is returned rather than a
// value that merely looks valid.
//
// It is meant for dynamic MPDs where each Period has a start time,
// but it can also be used for the start-over case where a dynamic MPD
// has just turned into a static MPD and still has availabilityStartTime,
// with the same value as in the dynamic case.
func (p *Period) AbsoluteStart(m *MPD) (float64, error) {
	if m == nil {
		return 0, ErrParentNotSet
	}
	if m.AvailabilityStartTime == "" {
		return 0, ErrASTRequired
	}
	ast, err := m.AvailabilityStartTime.ConvertToSeconds()
	if err != nil {
		return 0, err
	}
	pStart, err := p.GetStart()
	if err != nil {
		return 0, err
	}
	return ast + pStart.Seconds(), nil
}

func (p *Period) GetIndex() (int, error) {
	m := p.Parent()
	if m == nil {
		return -1, ErrParentNotSet
	}
	for i, period := range m.Periods {
		if period == p {
			return i, nil
		}
	}
	return -1, ErrPeriodNotFound
}

// PeriodType is the type of period
type PeriodType int

const (
	PTBad PeriodType = iota
	PTRegular
	PTEarlyAvailable
	PTEarlyTerminated
	PTRegularOrEarlyTerminated
)

func (p PeriodType) String() string {
	switch p {
	case PTRegular:
		return "regular"
	case PTEarlyAvailable:
		return "early-available"
	case PTEarlyTerminated:
		return "early-terminated"
	}
	return "unknown"
}

// GetType returns the type of period.
func (p *Period) GetType() (PeriodType, error) {
	m := p.Parent()
	if m == nil {
		return PTBad, ErrParentNotSet
	}
	nrPeriods := len(m.Periods)
	idx, err := p.GetIndex()
	if err != nil {
		return PTBad, err
	}
	isEarlyTerminated := func(p *Period, m *MPD, idx, nrPeriods int) bool {
		return p.Duration != nil && (m.MinimumUpdatePeriod != nil ||
			(idx < nrPeriods-1 && m.Periods[idx+1].Start != nil))
	}
	if p.Start != nil {
		if isEarlyTerminated(p, m, idx, nrPeriods) {
			return PTEarlyTerminated, nil
		}
		return PTRegular, nil
	}
	// No start attribute
	if idx > 0 && m.Periods[idx-1].Duration != nil {
		// Regular or Early Terminated
		if isEarlyTerminated(p, m, idx, nrPeriods) {
			return PTEarlyTerminated, nil
		}
		return PTRegularOrEarlyTerminated, nil
	}
	if m.GetType() == DYNAMIC_TYPE && (idx == 0 || m.Periods[idx-1].Duration == nil) {
		return PTEarlyAvailable, nil
	}
	return PTRegular, nil
}

// GetStart returns the period's start time in seconds (relative to availabilityStartTime if present).
//
// An explicit Period@start always wins. Otherwise the start is the previous
// period's start plus its duration, as described in ISO/IEC 23009-1 Section
// 5.3.2.1. The first period of a static MPD without a start starts at 0. If the
// start cannot be determined (a dynamic MPD whose first period has no start, or
// a period whose predecessor has no duration), GetStart returns an error rather
// than 0.
func (p *Period) GetStart() (Duration, error) {
	m := p.Parent()
	if m == nil {
		return 0, ErrParentNotSet
	}
	if p.Start != nil {
		return *p.Start, nil
	}
	idx, err := p.GetIndex()
	if err != nil {
		return 0, err
	}
	if idx > 0 {
		prev := m.Periods[idx-1]
		if prev.Duration != nil {
			prevStart, err := prev.GetStart()
			if err != nil {
				return 0, fmt.Errorf("cannot get start of previous period: %w", err)
			}
			return prevStart + *prev.Duration, nil
		}
		return 0, ErrUnknownPeriodStart
	}
	// first period of static, but no start => start = 0
	if m.GetType() == STATIC_TYPE {
		return 0, nil
	}
	return 0, ErrUnknownPeriodStart
}

// GetDuration returns the period's duration.
//
// An explicit Period@duration always wins. Otherwise the duration is derived
// according to ISO/IEC 23009-1 Section 5.3.2.1:
//
//   - In a static MPD, the end of a period is the start of the next period. For
//     the last period it is MediaPresentationDuration. Both the period's own
//     start and the end are derived independently, so a period without an
//     explicit start still gets a duration if its start can be derived.
//   - In a dynamic MPD, the end of a period is the start of the next period,
//     and both periods need an explicit or derived start. The duration of the
//     last period is unknown, since a dynamic MPD has no end.
//
// If the duration cannot be determined, GetDuration returns an error rather
// than a made-up value. A zero duration is only returned when it was actually
// derived (or explicitly signalled).
func (p *Period) GetDuration() (Duration, error) {
	if p.Duration != nil {
		return *p.Duration, nil
	}
	m := p.Parent()
	if m == nil {
		return 0, ErrParentNotSet
	}
	nrPeriods := len(m.Periods)
	idx, err := p.GetIndex()
	if err != nil {
		return 0, err
	}
	var end Duration
	switch m.GetType() {
	case STATIC_TYPE:
		if idx < nrPeriods-1 {
			// The next period's start may be explicit. It must not be derived
			// from this period's duration, since that would be circular.
			next := m.Periods[idx+1]
			if next.Start == nil {
				return 0, ErrUnknownPeriodDur
			}
			end = *next.Start
		} else {
			if m.MediaPresentationDuration == nil {
				return 0, ErrNoMediaPresentationDuration
			}
			end = *m.MediaPresentationDuration
		}
	default: // dynamic
		if idx == nrPeriods-1 {
			// A dynamic MPD has no end, so the last period's duration is unknown.
			return 0, ErrUnknownPeriodDur
		}
		next := m.Periods[idx+1]
		if next.Start == nil {
			return 0, ErrUnknownPeriodDur
		}
		end = *next.Start
	}
	start, err := p.GetStart()
	if err != nil {
		// The start of this period is needed to derive its duration, and it
		// cannot be determined either.
		return 0, ErrUnknownPeriodDur
	}
	if end < start {
		// The MPD's timing information is inconsistent.
		return 0, ErrUnknownPeriodDur
	}
	return end - start, nil
}

// Clone returns a deep copy of the Period with parent links set.
//
// The copy is independent of the original: changing its attributes, its
// AdaptationSets or anything below them does not affect the original. Its
// children point at the copy, not at the original Period. The copy has no MPD
// parent, since a Period does not know which MPD it will belong to; append it
// to an MPD (AppendPeriod) to derive its timing there.
func (p *Period) Clone() *Period {
	pc := deepcopy.MustAnything(p).(*Period)
	pc.SetParents()
	return pc
}
