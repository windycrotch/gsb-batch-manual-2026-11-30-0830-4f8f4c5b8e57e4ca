//! Attribution samples built in memory: an older `.rhr` (one flagged frame
//! per MOMENT) and a newer one (one flagged frame per HIT), resolved
//! against a small hand-built map.
//!
//! These pin the joint resolution: cursor-guided reattribution settles
//! which note each flag stands for, supplementation then tops the result
//! up to the header's hit count from the notes still unhit, and neither
//! stage may invent a hit the cursor never made or exceed what the header
//! names.
//!
//! The replays are `Replay` values only; nothing here writes a file
//! (project hard rule #1). The crash-anomaly speed samples cover a forged
//! header: the window must stay finite and positive so nothing downstream
//! sizes a buffer from it.

use rhythia_formats::map::{Map, Note};
use rhythia_formats::rhr::{Frame, Origin, Replay, V_BEATMAP_HASH, V_FAIL_TIME};
use rhythia_sim::hitreg::{hit_window_ms, judge, match_hits, MatchOutcome};
use rhythia_sim::integrity;

/// Three notes at 1000 ms across the top row: world (-1, 0), (0, 0),
/// (1, 0). A cursor at (0.5, 0) covers the middle and right ones only;
/// one at (0, 0) covers the middle one only.
fn three_in_a_row() -> Map {
    Map {
        notes: vec![
            Note {
                time_ms: 1000,
                x: 0.0,
                y: 1.0,
            },
            Note {
                time_ms: 1000,
                x: 1.0,
                y: 1.0,
            },
            Note {
                time_ms: 1000,
                x: 2.0,
                y: 1.0,
            },
        ],
        ..Default::default()
    }
}

fn frame(ms: f64, x: f32, y: f32) -> Frame {
    Frame {
        ms,
        x,
        y,
        health: 1.0,
        hit: true,
    }
}

/// A passed run of the given file version: `hits`/`misses` are its header,
/// `frames` are the flagged frames it recorded (cursor in world units).
/// Accuracy follows the header exactly, so an honest replay verifies.
fn run(version: i32, hits: i32, misses: i32, frames: Vec<Frame>) -> Replay {
    let judged = (hits + misses).max(1) as f32;
    Replay {
        version,
        timestamp_ticks: 0,
        player_name: String::new(),
        legacy_map_id: String::new(),
        map_id: 0,
        start_from_ms: 0,
        mode: String::new(),
        passed: true,
        mods: "[]".into(),
        spin: false,
        speed: 1.0,
        total_score: 0,
        accuracy_pct: hits as f32 / judged * 100.0,
        hits,
        misses,
        points: 0.0,
        fail_time_ms: -1,
        beatmap_hash: String::new(),
        pitch_lock: false,
        frames,
        trailing_bytes: 0,
        origin: Origin::Rhr,
    }
}

fn hits_of(outcome: &MatchOutcome) -> Vec<bool> {
    outcome.results.iter().map(|r| r.hit).collect()
}

fn times_of(outcome: &MatchOutcome) -> Vec<Option<f64>> {
    outcome.results.iter().map(|r| r.hit_ms).collect()
}

/// The older recorder's sample: one flag at 1010 ms with the cursor at
/// (0.5, 0), covering the middle and right notes of [`three_in_a_row`].
fn legacy_moment() -> Replay {
    run(V_FAIL_TIME, 2, 1, vec![frame(1010.0, 0.5, 0.0)])
}

/// The newer recorder's sample: the same cursor moment, but written one
/// flag per hit, so it may only ever stand for one note.
fn newer_hits() -> Replay {
    let mut older = legacy_moment();
    older.version = V_BEATMAP_HASH;
    older
}

#[test]
fn an_older_sample_tops_up_only_the_notes_still_unhit_after_reattribution() {
    // Timing alone hands the lone flag to the FIRST note. The cursor was
    // over the middle one, so reattribution moves the flag there; the top
    // up then fills the right note, which the cursor also covered, and
    // NOT the first note (the cursor never touched it).
    let map = three_in_a_row();
    let outcome = judge(&legacy_moment(), &map.notes);
    assert_eq!(
        hits_of(&outcome),
        [false, true, true],
        "the flag's note follows the cursor, and the top-up takes the covered neighbour"
    );
    // The middle note owns the flagged frame; the right note was taken
    // along in the same moment, so it shares the stamp.
    assert_eq!(outcome.results[1].hit_ms, Some(1010.0));
    assert_eq!(outcome.results[2].hit_ms, Some(1010.0));
    assert_eq!(outcome.orphan_flags, 0);
    // The first note was the pre-reattribution hit and must stay a miss:
    // no top-up may smuggle it back in.
    assert_eq!(outcome.results[0].hit_ms, None);
}

#[test]
fn an_older_sample_is_consistent_once_the_top_up_meets_the_header() {
    let map = three_in_a_row();
    let report = integrity::verify_replay(&legacy_moment(), &map);
    assert!(
        report.consistent(),
        "{:?}",
        report.failed_checks().collect::<Vec<_>>()
    );
    assert_eq!(
        (
            report.derived_hits,
            report.derived_misses,
            report.attempted_notes
        ),
        (2, 1, 3)
    );
    assert!(report.flags_are_moments);
}

#[test]
fn the_top_up_is_capped_by_the_header_and_reports_any_shortfall() {
    // The header claims three hits but the one flagged moment only
    // accounts for two: the first note was never under the cursor. The
    // missing hit is reported, not quietly invented.
    let mut replay = legacy_moment();
    replay.hits = 3;
    replay.misses = 0;
    replay.accuracy_pct = 100.0;
    let map = three_in_a_row();
    let outcome = judge(&replay, &map.notes);
    assert_eq!(hits_of(&outcome), [false, true, true]);
    assert_eq!(
        outcome.derived_hits(),
        2,
        "no more than the flags account for"
    );

    let report = integrity::verify_replay(&replay, &map);
    let failed: Vec<&str> = report.failed_checks().map(|c| c.name).collect();
    assert!(
        failed.contains(&"matched hits == header hits"),
        "{failed:?}"
    );
    let hits_check = report
        .checks
        .iter()
        .find(|c| c.name == "matched hits == header hits")
        .unwrap();
    assert_eq!(
        (hits_check.expected.as_str(), hits_check.actual.as_str()),
        ("3", "2")
    );
    assert!(!report.consistent());
}

#[test]
fn the_top_up_never_adds_a_note_the_cursor_was_not_on() {
    // Two adjacent notes 5 ms apart; the cursor sits on the first one's
    // centre a whole cell from the second. A header of two hits cannot
    // make the second a hit.
    let map = Map {
        notes: vec![
            Note {
                time_ms: 1000,
                x: 1.0,
                y: 1.0,
            },
            Note {
                time_ms: 1005,
                x: 2.0,
                y: 1.0,
            },
        ],
        ..Default::default()
    };
    let replay = run(V_FAIL_TIME, 2, 0, vec![frame(1010.0, 0.0, 0.0)]);
    let outcome = judge(&replay, &map.notes);
    assert_eq!(hits_of(&outcome), [true, false]);
    assert_eq!(
        outcome.derived_hits(),
        1,
        "the header's second hit stays unaccounted for"
    );
}

#[test]
fn the_top_up_is_a_fixed_point_of_the_joint_resolution() {
    // Resolving the same older replay a second time must land on the same
    // verdicts and stamps: the top-up must not re-run against its own
    // output and add a fresh note. Exercised on a sample where the header
    // names MORE hits than any flagged moment can account for, so the
    // top-up is short and the loop keeps returning to a short total: it
    // must settle, not drift.
    let map = three_in_a_row();
    let mut replay = legacy_moment();
    replay.hits = 3;
    replay.misses = 0;
    replay.accuracy_pct = 100.0;
    let first = judge(&replay, &map.notes);
    for _ in 0..8 {
        let again = judge(&replay, &map.notes);
        assert_eq!(hits_of(&again), hits_of(&first));
        assert_eq!(times_of(&again), times_of(&first));
        assert_eq!(again.orphan_flags, first.orphan_flags);
    }
    assert_eq!(first.derived_hits(), 2, "the flags cannot reach the header");
}

#[test]
fn a_newer_sample_keeps_one_flag_per_hit_and_is_never_topped_up() {
    // The same cursor moment from the newer recorder: its one flag means
    // one hit, so the header's second hit may not be manufactured.
    let map = three_in_a_row();
    let newer = newer_hits();
    let outcome = judge(&newer, &map.notes);
    assert_eq!(outcome.derived_hits(), 1, "one flag is one hit");
    assert_eq!(newer.flagged_frames(), 1);
    assert!(!integrity::verify_replay(&newer, &map).consistent());
}

#[test]
fn a_newer_sample_resolves_exactly_like_the_plain_matcher() {
    // With no top-up the joint resolution must reduce to the timing walk
    // plus cursor-guided reattribution, so the two entry points agree.
    let map = three_in_a_row();
    let newer = newer_hits();
    let by_judge = judge(&newer, &map.notes);
    let by_match = match_hits(&map.notes, &newer.frames, hit_window_ms(&newer));
    assert_eq!(hits_of(&by_judge), hits_of(&by_match));
    assert_eq!(times_of(&by_judge), times_of(&by_match));
    assert_eq!(by_judge.orphan_flags, by_match.orphan_flags);
}

#[test]
fn repeated_attribution_of_the_same_sample_is_stable() {
    let map = three_in_a_row();
    let legacy = legacy_moment();
    let first = judge(&legacy, &map.notes);
    for _ in 0..8 {
        let again = judge(&legacy, &map.notes);
        assert_eq!(hits_of(&again), hits_of(&first));
        assert_eq!(times_of(&again), times_of(&first));
        assert_eq!(again.orphan_flags, first.orphan_flags);
    }
    // Attaching another map and coming back does not leave residue: the
    // resolution is a pure function of (replay, notes).
    let mut moved = legacy.clone();
    let wrong = Map {
        notes: vec![Note {
            time_ms: 4000,
            x: 0.0,
            y: 0.0,
        }],
        ..Default::default()
    };
    rhythia_sim::timebase::normalize(&mut moved, &wrong);
    let back = judge(&moved, &map.notes);
    assert_eq!(hits_of(&back), hits_of(&first));
}

#[test]
fn reattribution_never_shares_one_flagged_frame_between_two_notes() {
    // Three notes at one moment, taken out of chart order. After the
    // cursor untangles them each hit note owns its own flag: no note may
    // claim a frame another note also claims.
    let map = Map {
        notes: vec![
            Note {
                time_ms: 1000,
                x: 0.0,
                y: 1.0,
            },
            Note {
                time_ms: 1000,
                x: 1.0,
                y: 1.0,
            },
            Note {
                time_ms: 1000,
                x: 2.0,
                y: 1.0,
            },
        ],
        ..Default::default()
    };
    let frames = vec![
        frame(1000.0, 0.0, 0.0),
        frame(1004.0, 1.0, 0.0),
        frame(1008.0, -1.0, 0.0),
    ];
    let outcome = judge(&run(V_BEATMAP_HASH, 3, 0, frames), &map.notes);
    assert_eq!(outcome.derived_hits(), 3);
    let mut stamps: Vec<f64> = outcome.results.iter().map(|r| r.hit_ms.unwrap()).collect();
    stamps.sort_by(|a, b| a.total_cmp(b));
    stamps.dedup();
    assert_eq!(
        stamps.len(),
        3,
        "duplicate flagged frame in the attribution"
    );
}

#[test]
fn reattribution_runs_before_the_top_up_so_a_moved_flag_is_not_double_counted() {
    // Three notes at one moment across the top row. The lone flag is
    // stamped at the first note's time, but the cursor is at world 0.5,
    // over the second and third notes and nowhere near the first. The
    // header names two hits.
    //
    // Reattribution must move the flag to the second note FIRST; the
    // top-up then fills the third, which the cursor also covered. It must
    // NOT look at the second note (now a hit through reattribution) and
    // add it a second time. That is what "the top-up only acts on notes
    // still unhit after reattribution" buys: the two hits land on the
    // notes the cursor actually covered.
    let map = Map {
        notes: vec![
            Note {
                time_ms: 1000,
                x: 0.0,
                y: 1.0,
            },
            Note {
                time_ms: 1000,
                x: 1.0,
                y: 1.0,
            },
            Note {
                time_ms: 1000,
                x: 2.0,
                y: 1.0,
            },
        ],
        ..Default::default()
    };
    let replay = run(V_FAIL_TIME, 2, 1, vec![frame(1004.0, 0.5, 0.0)]);
    let outcome = judge(&replay, &map.notes);
    assert_eq!(outcome.derived_hits(), 2, "the header's two hits, no more");
    assert_eq!(
        hits_of(&outcome),
        [false, true, true],
        "the flag follows the cursor, and the top-up adds the other covered note"
    );
    assert_eq!(
        outcome.results[0].hit_ms, None,
        "the first note was never under the cursor"
    );
    let report = integrity::verify_replay(&replay, &map);
    assert!(
        report.consistent(),
        "{:?}",
        report.failed_checks().collect::<Vec<_>>()
    );
}

#[test]
fn the_top_up_accounts_for_hits_across_two_moments() {
    // Two flagged moments, four notes: the left pair at 1000 and the right
    // pair at 3000. Each moment's cursor sits between the two notes of its
    // pair and covers both, so each flag stands for two hits; a header of
    // four is exactly met, from two flags.
    let map = Map {
        notes: vec![
            Note {
                time_ms: 1000,
                x: 0.0,
                y: 1.0,
            },
            Note {
                time_ms: 1000,
                x: 1.0,
                y: 1.0,
            },
            Note {
                time_ms: 3000,
                x: 1.0,
                y: 1.0,
            },
            Note {
                time_ms: 3000,
                x: 2.0,
                y: 1.0,
            },
        ],
        ..Default::default()
    };
    let frames = vec![frame(1008.0, -0.5, 0.0), frame(3008.0, 0.5, 0.0)];
    let replay = run(V_FAIL_TIME, 4, 0, frames);
    let outcome = judge(&replay, &map.notes);
    assert_eq!(hits_of(&outcome), [true, true, true, true]);
    let report = integrity::verify_replay(&replay, &map);
    assert!(
        report.consistent(),
        "{:?}",
        report.failed_checks().collect::<Vec<_>>()
    );
    assert_eq!((report.flagged_frames, report.derived_hits), (2, 4));
}

#[test]
fn an_absurd_speed_header_keeps_the_window_finite_and_positive() {
    // The parser only rejects a stored speed that is not > 0, and even a
    // value that IS positive can be absurd; an in-memory replay can carry
    // NaN too. The window sizes buffers downstream, so it must stay a
    // sane, finite, positive number in every case, and the joint
    // resolution must not blow up on any of them. Which notes land inside
    // a 0.55 ms window is beside the point; the count never exceeds the
    // header and nothing panics.
    let map = three_in_a_row();
    for speed in [f32::NAN, f32::INFINITY, 1.0e9, -5.0, 0.0, 1.0e-9] {
        let mut replay = legacy_moment();
        replay.speed = speed;
        let window = hit_window_ms(&replay);
        assert!(
            window.is_finite() && window > 0.0 && window <= 55.0 * 4.0,
            "speed {speed} gave window {window}"
        );
        let outcome = judge(&replay, &map.notes);
        assert!(outcome.derived_hits() <= 2, "speed {speed}");
    }
    // The degenerate speeds that collapse the window must not change what
    // a normal run reads: NaN and +inf both fold to a finite window.
    for speed in [f32::NAN, f32::INFINITY] {
        let mut replay = legacy_moment();
        replay.speed = speed;
        assert_eq!(
            judge(&replay, &map.notes).derived_hits(),
            2,
            "speed {speed}"
        );
    }
}
