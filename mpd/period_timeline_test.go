package mpd_test

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/Eyevinn/dash-mpd/mpd"
	"github.com/stretchr/testify/require"
)

// dynamicMultiPeriodMPD is a dynamic MPD with three periods:
//
//   - period 0 has an explicit start (PT0S) and duration (PT30S),
//   - period 1 has neither, so both derive from period 0,
//   - period 2 has an explicit start (PT70S) but no duration, so its duration
//     is unknown, since a dynamic MPD has no end.
const dynamicMultiPeriodMPD = `<?xml version="1.0" encoding="UTF-8"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" profiles="urn:mpeg:dash:profile:isoff-live:2011"
     type="dynamic" availabilityStartTime="2024-01-01T00:00:00Z" publishTime="2024-01-01T00:10:00Z"
     minimumUpdatePeriod="PT2S" minBufferTime="PT2S">
  <Period id="p0" start="PT0S" duration="PT30S">
    <AdaptationSet id="1" mimeType="video/mp4" segmentAlignment="true">
      <SegmentTemplate media="v/$RepresentationID$/$Number$.m4s" initialization="v/$RepresentationID$/init.mp4"
                       duration="2" startNumber="1" timescale="1"></SegmentTemplate>
      <Representation id="v1" bandwidth="1000000"></Representation>
      <Representation id="v2" bandwidth="2000000"></Representation>
    </AdaptationSet>
    <AdaptationSet id="2" mimeType="audio/mp4">
      <SegmentTemplate media="a/$RepresentationID$/$Number$.m4s" initialization="a/$RepresentationID$/init.mp4"
                       duration="2" startNumber="1" timescale="1"></SegmentTemplate>
      <Representation id="a1" bandwidth="64000"></Representation>
    </AdaptationSet>
  </Period>
  <Period id="p1">
    <AdaptationSet id="3" mimeType="video/mp4">
      <SegmentTemplate media="v/$RepresentationID$/$Number$.m4s" initialization="v/$RepresentationID$/init.mp4"
                       duration="2" startNumber="1" timescale="1"></SegmentTemplate>
      <Representation id="v1" bandwidth="1000000"></Representation>
    </AdaptationSet>
  </Period>
  <Period id="p2" start="PT70S">
    <AdaptationSet id="4" mimeType="video/mp4">
      <SegmentTemplate media="v/$RepresentationID$/$Number$.m4s" initialization="v/$RepresentationID$/init.mp4"
                       duration="2" startNumber="1" timescale="1"></SegmentTemplate>
      <Representation id="v1" bandwidth="1000000"></Representation>
    </AdaptationSet>
  </Period>
</MPD>`

// staticMultiPeriodMPD is a static MPD with three periods:
//
//   - period 0 has no start but an explicit duration (PT40S). As the first
//     period of a static MPD its start is 0,
//   - period 1 has no explicit start, so it derives PT40S from period 0's
//     start and duration, and gets a duration from period 2's explicit start,
//   - period 2 has no duration, so it is bounded by
//     mediaPresentationDuration.
const staticMultiPeriodMPD = `<?xml version="1.0" encoding="UTF-8"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" profiles="urn:mpeg:dash:profile:isoff-on-demand:2011"
     type="static" mediaPresentationDuration="PT100S" minBufferTime="PT2S">
  <Period id="s0" duration="PT40S">
    <AdaptationSet id="1" mimeType="video/mp4">
      <Representation id="v1" bandwidth="1000000">
        <SegmentBase indexRange="0-999"><Initialization range="0-999"></Initialization></SegmentBase>
      </Representation>
    </AdaptationSet>
  </Period>
  <Period id="s1">
    <AdaptationSet id="2" mimeType="video/mp4">
      <Representation id="v1" bandwidth="1000000">
        <SegmentBase indexRange="0-999"><Initialization range="0-999"></Initialization></SegmentBase>
      </Representation>
    </AdaptationSet>
  </Period>
  <Period id="s2" start="PT90S">
    <AdaptationSet id="3" mimeType="video/mp4">
      <Representation id="v1" bandwidth="1000000">
        <SegmentBase indexRange="0-999"><Initialization range="0-999"></Initialization></SegmentBase>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>`

func readT(t *testing.T, str string) *mpd.MPD {
	t.Helper()
	m, err := mpd.ReadFromString(str)
	require.NoError(t, err)
	require.NotNil(t, m)
	return m
}

func startSeconds(t *testing.T, p *mpd.Period) float64 {
	t.Helper()
	d, err := p.GetStart()
	require.NoError(t, err)
	return d.Seconds()
}

func durationSeconds(t *testing.T, p *mpd.Period) float64 {
	t.Helper()
	d, err := p.GetDuration()
	require.NoError(t, err)
	return d.Seconds()
}

// TestDynamicMultiPeriodTimeline checks that a dynamic MPD with several
// periods gets a stable, ISO/IEC 23009-1 Section 5.3.2.1 derived timeline:
// explicit starts win, missing starts come from the previous period's start
// plus duration, and durations come from the next period's start.
func TestDynamicMultiPeriodTimeline(t *testing.T) {
	m := readT(t, dynamicMultiPeriodMPD)
	require.Len(t, m.Periods, 3)

	wantStarts := []float64{0, 30, 70}
	wantDurations := []float64{30, 40}
	// Period 0 signals a duration while minimumUpdatePeriod is present, so it
	// may still be extended: early-terminated. Period 1 derives its start from
	// period 0's duration but has no duration of its own: regular or
	// early-terminated. Period 2 has an explicit start and no duration: regular.
	wantTypes := []mpd.PeriodType{mpd.PTEarlyTerminated, mpd.PTRegularOrEarlyTerminated, mpd.PTRegular}
	for i, p := range m.Periods {
		require.Equal(t, wantStarts[i], startSeconds(t, p), "start of period %d", i)
		require.Equal(t, wantTypes[i], mustType(t, p), "type of period %d", i)
		if i < len(wantDurations) {
			require.Equal(t, wantDurations[i], durationSeconds(t, p), "duration of period %d", i)
		}
	}

	// The last period of a dynamic MPD has no end, so its duration must not be
	// invented.
	_, err := m.Periods[2].GetDuration()
	require.ErrorIs(t, err, mpd.ErrUnknownPeriodDur)

	// Absolute starts follow from availabilityStartTime. The AST is 2024-01-01,
	// which is not the Unix epoch, so this checks that the AST is actually used.
	ast, err := m.AvailabilityStartTime.ConvertToSeconds()
	require.NoError(t, err)
	for i, p := range m.Periods {
		got, err := p.AbsoluteStart(m)
		require.NoError(t, err)
		require.Equal(t, ast+wantStarts[i], got, "absolute start of period %d", i)
	}
}

// TestStaticMultiPeriodTimeline checks that a static MPD's periods get their
// start and duration in both directions, and that the last period is bounded
// by mediaPresentationDuration.
func TestStaticMultiPeriodTimeline(t *testing.T) {
	m := readT(t, staticMultiPeriodMPD)
	require.Len(t, m.Periods, 3)

	wantStarts := []float64{0, 40, 90}
	wantDurations := []float64{40, 50, 10} // PT40S, PT90S-PT40S, PT100S-PT90S
	for i, p := range m.Periods {
		require.Equal(t, wantStarts[i], startSeconds(t, p), "start of period %d", i)
		require.Equal(t, wantDurations[i], durationSeconds(t, p), "duration of period %d", i)
	}

	// Period 0 signals a duration, so it is regular. Period 1 has no start of
	// its own but inherits one from period 0's duration: regular or early
	// terminated. Period 2 has an explicit start: regular.
	wantTypes := []mpd.PeriodType{mpd.PTRegular, mpd.PTRegularOrEarlyTerminated, mpd.PTRegular}
	for i, p := range m.Periods {
		require.Equal(t, wantTypes[i], mustType(t, p), "type of period %d", i)
	}

	// A static single-period MPD without a start treats the start as 0.
	single := readT(t, `<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static"
		mediaPresentationDuration="PT1M"><Period id="only"></Period></MPD>`)
	require.Equal(t, 0.0, startSeconds(t, single.Periods[0]))
	require.Equal(t, 60.0, durationSeconds(t, single.Periods[0]))
}

// TestStaticPeriodDurationWithoutStart checks that GetDuration does not depend
// on an explicit Period@start when the start can be derived. This keeps the
// copy of a period consistent with the original.
func TestPeriodNoStartButDerivableDuration(t *testing.T) {
	m := readT(t, `<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" mediaPresentationDuration="PT2M">
		<Period id="a"></Period>
		<Period id="b" start="PT90S"></Period>
	</MPD>`)
	require.Equal(t, 90.0, durationSeconds(t, m.Periods[0]))
	require.Equal(t, 30.0, durationSeconds(t, m.Periods[1]))
}

func mustType(t *testing.T, p *mpd.Period) mpd.PeriodType {
	t.Helper()
	pt, err := p.GetType()
	require.NoError(t, err)
	return pt
}

// TestStaticTimelineWithoutMediaPresentationDuration checks that a static MPD
// without mediaPresentationDuration still derives starts and the durations of
// all non-last periods, and that the last period's duration stays unknown
// instead of being fabricated as 0.
func TestStaticTimelineWithoutMediaPresentationDuration(t *testing.T) {
	m := readT(t, `<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static">
		<Period id="a" start="PT0S" duration="PT10S"></Period>
		<Period id="b" start="PT10S" duration="PT20S"></Period>
		<Period id="c" start="PT30S"></Period>
	</MPD>`)
	require.Equal(t, 10.0, durationSeconds(t, m.Periods[0]))
	require.Equal(t, 20.0, durationSeconds(t, m.Periods[1]))
	_, err := m.Periods[2].GetDuration()
	require.ErrorIs(t, err, mpd.ErrNoMediaPresentationDuration)
	require.Equal(t, 30.0, startSeconds(t, m.Periods[2]))
}

// TestSubSecondTimeline checks that derived times keep the Duration precision
// instead of being rounded to whole seconds.
func TestSubSecondTimeline(t *testing.T) {
	m := readT(t, `<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="dynamic"
		availabilityStartTime="2024-01-01T00:00:00Z">
		<Period id="p0" start="PT0S" duration="PT1.5S"></Period>
		<Period id="p1"></Period>
	</MPD>`)
	got, err := m.Periods[1].GetStart()
	require.NoError(t, err)
	require.Equal(t, mpd.Duration(1500*time.Millisecond), got)
}

// TestDynamicLastPeriodDurationNotFabricated checks that the last period of a
// dynamic MPD never gets a duration, whether or not it has an explicit start.
func TestDynamicLastPeriodDurationNotFabricated(t *testing.T) {
	for _, start := range []string{``, ` start="PT10S"`} {
		m := readT(t, `<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="dynamic"
			availabilityStartTime="2024-01-01T00:00:00Z">
			<Period id="p0" start="PT0S" duration="PT10S"></Period>
			<Period id="p1"`+start+`></Period></MPD>`)
		_, err := m.Periods[1].GetDuration()
		require.ErrorIs(t, err, mpd.ErrUnknownPeriodDur, "with explicit start %q", start)
	}
}

// TestPeriodUnknownValues checks that timing that cannot be determined is
// reported as an error and not silently returned as 0.
func TestPeriodUnknownValues(t *testing.T) {
	cases := []struct {
		desc string
		mpd  string
		idx  int // period whose start cannot be determined
	}{
		{
			desc: "dynamic first period without start or previous duration",
			mpd: `<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="dynamic"
				availabilityStartTime="2024-01-01T00:00:00Z"><Period id="p0"></Period></MPD>`,
			idx: 0,
		},
		{
			desc: "dynamic period after a period without duration",
			mpd: `<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="dynamic"
				availabilityStartTime="2024-01-01T00:00:00Z">
				<Period id="p0" start="PT0S"></Period><Period id="p1"></Period></MPD>`,
			idx: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.desc, func(t *testing.T) {
			m := readT(t, tc.mpd)
			_, err := m.Periods[tc.idx].GetStart()
			require.Error(t, err)
			require.True(t, errors.Is(err, mpd.ErrUnknownPeriodStart), "got %v", err)
		})
	}

	// A static period that is not last and whose successor has no start cannot
	// get a duration, even though the MPD declares mediaPresentationDuration.
	m := readT(t, `<MPD xmlns="urn:mpeg:dash:schema:mpd:2011"
		mediaPresentationDuration="PT2M"><Period id="a"></Period><Period id="b"></Period></MPD>`)
	_, err := m.Periods[0].GetDuration()
	require.ErrorIs(t, err, mpd.ErrUnknownPeriodDur)

	// A static last period without mediaPresentationDuration cannot get a
	// duration either.
	m = readT(t, `<MPD xmlns="urn:mpeg:dash:schema:mpd:2011"><Period id="a"></Period></MPD>`)
	_, err = m.Periods[0].GetDuration()
	require.ErrorIs(t, err, mpd.ErrNoMediaPresentationDuration)
}

// TestAbsoluteStartRequiresAST checks that an absolute start is not returned
// without an availabilityStartTime, since it would look valid but be wrong.
func TestAbsoluteStartRequiresAST(t *testing.T) {
	m := readT(t, `<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="static"
		mediaPresentationDuration="PT1M"><Period id="a"></Period></MPD>`)
	_, err := m.Periods[0].AbsoluteStart(m)
	require.ErrorIs(t, err, mpd.ErrASTRequired)
}

// TestCloneIsIndependent checks that a clone shares no mutable state with the
// original: modifying the copy's Periods, AdaptationSets or Representations
// must not write back to the original, and the copy must keep its own parent
// links so it can derive its timeline by itself.
func TestCloneIsIndependent(t *testing.T) {
	orig := readT(t, dynamicMultiPeriodMPD)

	cp := mpd.Clone(orig)
	require.NotSame(t, orig, cp)
	require.Len(t, cp.Periods, len(orig.Periods))

	// A method-style clone must give the same result.
	require.Equal(t, len(orig.Periods), len(orig.Clone().Periods))

	// Parent links point into the copy, not into the original.
	for i := range cp.Periods {
		require.Same(t, cp, cp.Periods[i].Parent(), "period %d parent", i)
		require.NotSame(t, orig, cp.Periods[i].Parent(), "period %d parent", i)
		require.NotSame(t, orig.Periods[i], cp.Periods[i], "period %d identity", i)
	}
	as := cp.Periods[0].AdaptationSets[0]
	require.Same(t, cp.Periods[0], as.Parent())
	rep := as.Representations[1]
	require.Same(t, as, rep.Parent())

	// The clone derives the same timeline as the original.
	for i := range cp.Periods {
		require.Equal(t, startSeconds(t, orig.Periods[i]), startSeconds(t, cp.Periods[i]))
	}

	// Mutating every level of the copy must not affect the original.
	cp.Periods[0].Id = "changed"
	*cp.Periods[0].Start = mpd.Duration(5 * time.Second)
	*cp.Periods[0].Duration = mpd.Duration(1 * time.Second)
	as.Id = mpd.Ptr(uint32(999))
	as.MimeType = "changed/type"
	rep.Bandwidth = 1
	rep.Id = "changed"
	cp.Periods[0].AdaptationSets = append(cp.Periods[0].AdaptationSets, mpd.NewAdaptationSet())
	cp.AppendPeriod(mpd.NewPeriod())
	cp.MediaPresentationDuration = mpd.Seconds2DurPtr(1)

	require.Equal(t, "p0", orig.Periods[0].Id)
	require.Equal(t, 0.0, orig.Periods[0].Start.Seconds())
	require.Equal(t, 30.0, orig.Periods[0].Duration.Seconds())
	require.Equal(t, mpd.Ptr(uint32(1)), orig.Periods[0].AdaptationSets[0].Id)
	require.Equal(t, "video/mp4", orig.Periods[0].AdaptationSets[0].MimeType)
	require.Equal(t, uint32(2000000), orig.Periods[0].AdaptationSets[0].Representations[1].Bandwidth)
	require.Equal(t, "v2", orig.Periods[0].AdaptationSets[0].Representations[1].Id)
	require.Len(t, orig.Periods[0].AdaptationSets, 2)
	require.Len(t, orig.Periods, 3)
	require.Nil(t, orig.MediaPresentationDuration)

	// The original's timeline is untouched.
	require.Equal(t, 30.0, startSeconds(t, orig.Periods[1]))

	// A cloned Period has parent links for its own children, but no MPD parent,
	// since it does not know which MPD will contain it.
	pc := orig.Periods[0].Clone()
	require.Nil(t, pc.Parent())
	require.Same(t, pc, pc.AdaptationSets[0].Parent())
	require.Same(t, pc.AdaptationSets[0], pc.AdaptationSets[0].Representations[0].Parent())

	// A period without an explicit start derives its start from the MPD it is
	// appended to, not from the MPD it was cloned from. In the original,
	// period 1 starts at 30s (period 0's start 0 + duration 30). In the new MPD,
	// the first period has a duration of 10s, so it must start at 10s.
	derived := orig.Periods[1].Clone()
	require.Equal(t, 30.0, startSeconds(t, orig.Periods[1]))
	dest := mpd.NewMPD(mpd.DYNAMIC_TYPE)
	dest.AvailabilityStartTime = mpd.DateTime("2024-01-01T00:00:00Z")
	first := mpd.NewPeriod()
	first.Start = mpd.Seconds2DurPtr(0)
	first.Duration = mpd.Seconds2DurPtr(10)
	dest.AppendPeriod(first)
	dest.AppendPeriod(derived)
	// derived is period 1 of the new MPD. Its start derives from the new first
	// period: 0 + 10 = 10. The original period 0's duration must not leak in.
	require.Equal(t, 10.0, startSeconds(t, derived), "the cloned period must be independent of the original")
}

// TestReReadRebuildsParents checks that re-reading or re-assembling an MPD
// re-establishes the parent links instead of keeping links to an older tree.
func TestReReadRebuildsParents(t *testing.T) {
	orig := readT(t, dynamicMultiPeriodMPD)

	// Re-read from bytes: the new tree must point at itself.
	raw, err := orig.WriteToString("", false)
	require.NoError(t, err)
	re, err := mpd.ReadFromString(raw)
	require.NoError(t, err)
	require.NotSame(t, orig, re)
	for i := range re.Periods {
		require.Same(t, re, re.Periods[i].Parent())
	}
	require.Equal(t, 30.0, startSeconds(t, re.Periods[1]))

	// The old and the new tree keep separate timelines even after the old one
	// is modified.
	d, err := re.Periods[0].GetDuration()
	require.NoError(t, err)
	*orig.Periods[0].Duration = mpd.Duration(time.Second)
	require.Equal(t, 30.0, d.Seconds())
	require.Equal(t, 30.0, startSeconds(t, re.Periods[1]))

	// Re-assemble an MPD from periods that were taken out of an existing tree.
	// SetParents must replace the stale links with links into the new tree.
	stale := readT(t, dynamicMultiPeriodMPD)
	rebuilt := mpd.NewMPD(mpd.DYNAMIC_TYPE)
	rebuilt.AvailabilityStartTime = mpd.DateTime("2024-01-01T00:00:00Z")
	rebuilt.Periods = []*mpd.Period{stale.Periods[0], stale.Periods[1], stale.Periods[2]}
	require.Same(t, stale, stale.Periods[1].Parent())
	rebuilt.SetParents()
	for i := range rebuilt.Periods {
		require.Same(t, rebuilt, rebuilt.Periods[i].Parent())
	}
	require.Equal(t, 30.0, startSeconds(t, rebuilt.Periods[1]))

	// A period whose children came from another tree gets its children
	// re-linked when SetParents is called.
	donor := readT(t, staticMultiPeriodMPD)
	moved := mpd.NewPeriod()
	moved.AdaptationSets = donor.Periods[0].AdaptationSets
	moved.EmptyAdaptationSets = []*mpd.AdaptationSetType{mpd.NewAdaptationSet()}
	require.Same(t, donor.Periods[0], moved.AdaptationSets[0].Parent())
	moved.SetParents()
	require.Same(t, moved, moved.AdaptationSets[0].Parent())
	require.Same(t, moved, moved.EmptyAdaptationSets[0].Parent())
	require.Same(t, moved.AdaptationSets[0], moved.AdaptationSets[0].Representations[0].Parent())

	// Re-linking through a clone also covers EmptyAdaptationSet.
	clonedMPD := mpd.Clone(donor)
	for i, p := range clonedMPD.Periods {
		require.Same(t, clonedMPD, p.Parent(), "period %d", i)
	}
}

// periodQuery is the result of asking a Period for its full timeline position.
type periodQuery struct {
	start, duration float64
	startErr        error
	durationErr     error
	ptype           mpd.PeriodType
}

// TestConcurrentTimelineQueries checks that querying starts, durations and
// types of the same MPD from many goroutines gives the same results as querying
// them serially, and that a clone does not interfere with the original.
func TestConcurrentTimelineQueries(t *testing.T) {
	m := readT(t, dynamicMultiPeriodMPD)
	clone := mpd.Clone(m)

	query := func(p *mpd.Period) periodQuery {
		s, sErr := p.GetStart()
		d, dErr := p.GetDuration()
		pt, ptErr := p.GetType()
		require.NoError(t, ptErr)
		return periodQuery{start: s.Seconds(), duration: d.Seconds(), startErr: sErr, durationErr: dErr, ptype: pt}
	}

	// Serial answers are the reference.
	want := make([]periodQuery, len(m.Periods))
	for i, p := range m.Periods {
		want[i] = query(p)
	}
	wantClone := make([]periodQuery, len(clone.Periods))
	for i, p := range clone.Periods {
		wantClone[i] = query(p)
	}

	const goroutines = 16
	const rounds = 50
	var wg sync.WaitGroup
	errs := make(chan string, goroutines*rounds)
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for r := 0; r < rounds; r++ {
				for i, p := range m.Periods {
					got := query(p)
					if !sameResult(got, want[i]) {
						errs <- "original timeline changed under concurrent load"
						return
					}
					// Interleave clone queries: the two trees must stay
					// independent.
					gotClone := query(clone.Periods[i])
					if !sameResult(gotClone, wantClone[i]) {
						errs <- "clone timeline changed under concurrent load"
						return
					}
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Error(e)
	}
}

func sameResult(a, b periodQuery) bool {
	return a.start == b.start &&
		a.duration == b.duration &&
		errors.Is(a.startErr, b.startErr) && (a.startErr == nil) == (b.startErr == nil) &&
		errors.Is(a.durationErr, b.durationErr) && (a.durationErr == nil) == (b.durationErr == nil) &&
		a.ptype == b.ptype
}
