package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/mantas6/tg/api"
	"github.com/mantas6/tg/config"
	"github.com/mantas6/tg/store"
	"github.com/mantas6/tg/timesig"
	"github.com/mantas6/tg/togglsync"
)

// cmdEnv is everything a command needs of its surroundings, as opposed to its
// own arguments: the context it runs under, where its output goes, the local
// store, the Toggl client, and the clock and calendar it reckons time in. The
// run* wiring in main.go builds one per invocation (see withEnv) and the cmd*
// functions take it as their first parameter, so their signatures are about the
// command — `tg add`'s timesign, `tg mod`'s entry number — rather than about
// re-threading the same six values through every one of them.
//
// A cmdEnv is read-only for the commands: nothing mutates it.
type cmdEnv struct {
	ctx context.Context
	w   io.Writer
	st  *store.Store

	// c is the Toggl client, nil exactly when tg has no credentials yet (see
	// offline). Commands never test it directly: they either tolerate its
	// absence via bestEffortPush or demand it via client.
	c *api.Client

	// workspaceID is the configured workspace new entries are filed under; 0
	// when tg is unauthenticated (see workspaceFor).
	workspaceID int64

	// userID is the authenticated user's own Toggl id, cached at `tg auth`
	// time (see cmdAuth). It scopes `tg total` to this user's tracked time
	// rather than the whole workspace's. It is 0 when tg is unauthenticated,
	// and also in configs written before the id was cached, in which case
	// cmdTotal discovers it from GET /me instead.
	userID int64

	// defaultProjectID is the project `tg default` stored in the config, nil
	// when none is set (or there is no config). Commands never read it
	// directly: it is only the fallback behind TOGGL_PROJECT_ID, and
	// scopedProjectID is the one place that precedence is applied.
	defaultProjectID *int64

	now time.Time
	loc *time.Location

	// day is the instant that stands in for now whenever a command resolves
	// WHICH calendar day it works on: the day `add` files an entry under, and
	// the day whose per-entry numbering `tg mod` addresses and whose last entry
	// it defaults to. It is now itself unless --date moved the command to
	// another day, in which case it is that day's LAST second, so the entries
	// already booked on it all count as started — the state today's entries are
	// in at the moment they are edited (see resolveDateFlag and cmdEnv.on).
	//
	// now stays the real clock either way. It is the entry's last-writer-wins
	// timestamp and what a push is stamped with, neither of which --date moves,
	// so the two are separate values rather than one clock the flag rewinds.
	day time.Time
}

// on returns a copy of env whose day (see cmdEnv.day) is at: env pointed at
// another calendar day. It is how --date reaches `add` and `mod` without every
// cmd* function growing a day parameter, and it copies rather than mutates so
// the env the wiring built keeps describing the real clock.
func (e *cmdEnv) on(at time.Time) *cmdEnv {
	moved := *e
	moved.day = at
	return &moved
}

// dayMoved reports whether the command works on a calendar day other than now's
// (in loc), i.e. whether --date named a later day. Naming today changes nothing
// about the command, so it does not count as moved.
func (e *cmdEnv) dayMoved() bool { return !sameDay(e.day, e.now, e.loc) }

// dayPhrase names the day the command works on the way its messages read it:
// "today" normally and "on 2026-08-25" when --date moved it, so one message
// serves both ("no entry tracked today to modify" / "no entry tracked on
// 2026-08-25 to modify").
func (e *cmdEnv) dayPhrase() string {
	if !e.dayMoved() {
		return "today"
	}
	return "on " + e.day.In(e.loc).Format(dateLayout)
}

// offline reports whether this invocation has no Toggl credentials, i.e. `tg
// auth` has not run (or its config was removed). tg is local-first, so the
// commands that only touch the local store keep working offline; the ones that
// cannot do anything without the API ask for the client explicitly and get a
// clear error instead (see client).
func (e *cmdEnv) offline() bool { return e.c == nil }

// client returns the Toggl client for a command that cannot work without it
// (push, pull, update, total), or config.ErrNotConfigured — the same "run
// `tg auth`" error a missing config produced before — when tg is offline. It is
// the single explicit place the credentials requirement is stated, rather than a
// nil check spread over the command bodies.
func (e *cmdEnv) client() (*api.Client, error) {
	if e.offline() {
		return nil, config.ErrNotConfigured
	}
	return e.c, nil
}

// currentUserID returns the authenticated user's Toggl id, which scopes
// `tg total` to their own tracked time. It is normally the id cached in the
// config at `tg auth` time (see cmdAuth); only a config written before the id
// was cached carries 0, and then it is fetched once from GET /me. Callers must
// already hold the client (total does), so an offline env is a programming
// error rather than a case handled here.
func (e *cmdEnv) currentUserID() (int64, error) {
	if e.userID != 0 {
		return e.userID, nil
	}
	c, err := e.client()
	if err != nil {
		return 0, err
	}
	me, err := c.Me(e.ctx)
	if err != nil {
		return 0, err
	}
	return me.ID, nil
}

// bestEffortPush sends the dirty local entries right after a local edit
// (`add`/`mod`/`del`) so Toggl reflects it immediately. It is best-effort by
// design: a failure is reported as a warning on the command's own output and the
// entry simply stays dirty for a later `tg push`, which is what keeps editing
// usable with no network — or with no credentials at all, where the push is
// skipped entirely.
func (e *cmdEnv) bestEffortPush() {
	if e.offline() {
		return
	}
	if _, err := togglsync.Push(e.ctx, e.st, e.c, e.now); err != nil {
		fmt.Fprintf(e.w, "warning: could not sync to Toggl: %v\n", err)
	}
}

// bestEffortPull reconciles today's remote changes into the store right before
// a local edit (`add`/`mod`/`del`/`cut`), so the edit is judged against what
// Toggl holds now: an entry added in the web app counts toward `add`'s overlap
// guard and the per-day numbering `mod`/`del`/`cut` address, and one changed
// there is not clobbered by a stale local copy on the push that follows. It is
// the same pull a bare `tg pull` runs (every project, entries modified since
// the start of today, no --force), so dirty local entries still win under
// last-writer-wins.
//
// Like bestEffortPush it never blocks the edit: offline it is skipped, and a
// failure is reported as a warning while the command goes on against the local
// store as it stands.
func (e *cmdEnv) bestEffortPull() {
	if e.offline() {
		return
	}
	if _, err := togglsync.Pull(e.ctx, e.st, e.c, nil, startOfDay(e.now, e.loc), e.now, false); err != nil {
		fmt.Fprintf(e.w, "warning: could not pull from Toggl: %v\n", err)
	}
}

// workspaceFor decides which workspace a newly created entry belongs to: the
// configured one when tg is authenticated, otherwise the workspace of the task
// the entry is filed under, which the local catalog knows because every cached
// task was fetched from that workspace. That is what lets `tg add` work while
// offline or after the config was lost, like `tg mod`/`tg del` always have,
// instead of refusing an edit the local store is perfectly able to record.
//
// Neither source knowing a workspace is a genuine dead end (the entry could
// never be pushed), so it is an error naming `tg auth`.
func (e *cmdEnv) workspaceFor(task store.Task) (int64, error) {
	if e.workspaceID != 0 {
		return e.workspaceID, nil
	}
	if task.WorkspaceID != 0 {
		return task.WorkspaceID, nil
	}
	return 0, fmt.Errorf("unknown workspace for task %q: %w", task.Name, config.ErrNotConfigured)
}

// addUsage is `tg add`'s usage line. Three places reject a call that names no
// task — the argument peeling in runAdd, cmdAdd's own guard, and the project
// resolver when only a project was given — so the line lives here once rather
// than being spelled out (and drifting) in each of them.
const addUsage = "usage: tg add <timesign> [project] <task-fragment>"

// cmdAdd records a single, already-stopped time entry from a timesign (see the
// timesig package and docs/timesig.md) and a task-title fragment. The created
// entry is complete (has a stop and a positive duration); tg has no timer, so
// this is the only way entries are created locally.
//
// All three timesign forms are accepted; a bare duration ("1:30") has no times
// of its own and picks up where the last entry ended (see addSpan).
//
// The task fragment is resolved with resolveTaskFragment scoped by projectID
// (from TOGGL_PROJECT_ID or the `tg default` project, see
// cmdEnv.scopedProjectID; or, for the 2-argument form
// `tg add <timesign> <project> <task>`, from the resolved project-name
// argument; see runAdd / resolveAddProject): 1 match -> create the entry;
// many -> error listing candidates (unless first, the `-1` flag, picks the top
// one); none -> error suggesting `tg update`. The entry is stored dirty so a
// later `tg push` (or the best-effort push below) sends it to Toggl.
//
// The new entry is pushed to Toggl immediately unless tg is offline; the push is
// best-effort so a sync failure just leaves the entry dirty (a warning is
// printed) for a later `tg push`. See cmdEnv.bestEffortPush.
//
// desc is the entry's free-form description (from `--desc`/`--description`); an
// empty desc leaves the description blank, matching the prior behavior.
//
// The entry lands on the day env points at (env.day, i.e. today unless --date
// named a later one), which is the day an absolute timesign is resolved on and
// the day a bare duration continues from; the confirmation line names that day
// when it is not today. Only the relative form has no meaning there, and
// addSpan refuses it.
func cmdAdd(env *cmdEnv, projectID *int64, first bool, timesign, fragment, desc string) error {
	start, stop, err := addSpan(env, timesign)
	if err != nil {
		return err
	}

	fragment = strings.TrimSpace(fragment)
	if fragment == "" {
		return errors.New(addUsage)
	}

	// Time is exclusive: refuse to record a span that collides with something
	// already tracked (a running entry counts as occupying everything from its
	// start onwards). Reported before the catalog lookup so the conflict is the
	// error the user sees.
	clashes, err := env.st.FindOverlapping(env.ctx, start, stop)
	if err != nil {
		return err
	}
	if len(clashes) > 0 {
		return fmt.Errorf("%s-%s overlaps existing entry %s",
			formatClock(start, env.loc), formatClock(stop, env.loc), overlapLabel(clashes[0], env.loc))
	}

	task, err := resolveTaskFragment(env.ctx, env.st, fragment, projectID, first)
	if err != nil {
		return err
	}

	workspaceID, err := env.workspaceFor(task)
	if err != nil {
		return err
	}
	taskID := task.ID
	projID := task.ProjectID
	// Carry the project's billable flag onto the entry: workspaces can
	// reject non-billable entries in billable projects.
	billable, err := projectBillable(env.ctx, env.st, projID)
	if err != nil {
		return err
	}
	dur := stop.Sub(start)
	if _, err := env.st.CreateEntry(env.ctx, store.Entry{
		WorkspaceID: workspaceID,
		ProjectID:   &projID,
		TaskID:      &taskID,
		Description: desc,
		Start:       start,
		Stop:        &stop,
		Duration:    int64(dur / time.Second),
		Billable:    billable,
		UpdatedAt:   env.now,
		Dirty:       true,
	}); err != nil {
		return err
	}
	label := task.Name
	if task.ProjectName != "" {
		label += " [" + task.ProjectName + "]"
	}
	fmt.Fprintf(env.w, "Added: %s  %s-%s (%s)%s\n",
		label, formatClock(start, env.loc), formatClock(stop, env.loc), formatHM(dur),
		dayNote(start, env.now, env.loc))
	// Push the new entry so Toggl reflects it immediately. Best-effort:
	// keep the local entry dirty for a later `tg push` if the sync fails.
	env.bestEffortPush()
	return nil
}

// addSpan resolves `tg add`'s timesign into the new entry's [start, stop).
//
// The absolute (9-:30) and relative (+:20) forms carry their own times, so they
// are handed to the timesig package unchanged. A bare duration (1:30) does not:
// it means "that long, starting where I left off", so it is anchored to the END
// of the last entry — store.LastEntry, the same subject `tg status` reports and
// a bare `tg mod` edits: today's newest already-started entry. Typing only the
// length is the common case of logging work back to back, and anchoring it to
// the last stop (rather than to now) keeps the day gapless.
//
// The anchor can be missing in two ways, both refused with an error naming the
// forms that do not need one rather than guessing a start:
//
//   - no entry today (a fresh day, so there is nothing to continue from);
//   - the last entry is still running, so it has no end to start at (the same
//     reason `tg mod +DURATION` refuses one).
//
// The resulting span is otherwise ordinary: the caller's overlap guard still
// applies, which is what catches a duration long enough to run into an entry
// already booked for later today (LastEntry skips those, so they are never the
// anchor).
//
// Every day-reckoning above is env.day's, not now's, so --date moves all of it
// to the day it names: the absolute form resolves on that day and the anchor is
// that day's last entry. The relative form is the exception — it counts back
// from the current 5-minute mark, which only exists today — so it is refused
// there rather than pinned to some invented hour of another day.
func addSpan(env *cmdEnv, timesign string) (time.Time, time.Time, error) {
	if !timesig.IsDuration(timesign) {
		if timesig.IsRelative(timesign) && env.dayMoved() {
			return time.Time{}, time.Time{}, fmt.Errorf(
				"a relative timesign counts back from now, so it cannot record time %s: give an absolute timesign (e.g. 9-:30) or a bare duration (e.g. 1:30) instead",
				env.dayPhrase())
		}
		if timesig.IsAt(timesign) && env.dayMoved() {
			return time.Time{}, time.Time{}, fmt.Errorf(
				"the @ timesign resolves to now, so it cannot record time %s: give an absolute timesign (e.g. 9-:30) or a bare duration (e.g. 1:30) instead",
				env.dayPhrase())
		}
		span, err := timesig.Parse(timesign, env.day, env.loc)
		if err != nil {
			return time.Time{}, time.Time{}, err
		}
		return span.Start, span.Stop, nil
	}
	dur, err := timesig.ParseDuration(timesign)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	last, err := env.st.LastEntry(env.ctx, env.day)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	if last == nil {
		return time.Time{}, time.Time{}, fmt.Errorf(
			"no entry tracked %s to continue from: give %s instead",
			env.dayPhrase(), anchorlessForms(env.dayMoved()))
	}
	if last.Running() {
		return time.Time{}, time.Time{}, fmt.Errorf(
			"the last entry is still running: it has no end time to continue from, give %s instead",
			anchorlessForms(env.dayMoved()))
	}
	start := *last.Stop
	return start, start.Add(dur), nil
}

// anchorlessForms names the timesigns that carry their own times, which is what
// `tg add`'s two missing-anchor refusals point the user at. On a day --date
// moved the command to there is no "now" for the relative form to count back
// from (see addSpan), so only the absolute one is offered.
func anchorlessForms(dayMoved bool) string {
	if dayMoved {
		return "an absolute timesign (e.g. 9-:30)"
	}
	return "an absolute timesign (e.g. 9-:30) or a relative one (e.g. +1:30)"
}

// cmdMod edits a single existing entry in place: its times (from a timesign),
// its description, or both. At least one change must be requested.
//
// ref selects the entry: its number on today's listing (see store.EntryByNum;
// the numbering is per-day and persistent), or 0 meaning "the last entry",
// resolved by store.LastEntry exactly as `tg status` resolves it — today only
// and never something that starts later today. --date points both at another
// (later) day instead, whose numbering and last entry are its own; see
// modTarget.
//
// The timesign is interpreted by form (see docs/timesig.md):
//
//	absolute (9-10:30)  start and stop are set on the ENTRY's calendar day,
//	                    not today's, so an edit never drags an entry onto
//	                    another day.
//	relative (+:20)     only the DURATION is taken and it EXTENDS the entry:
//	                    the start is kept and the stop moves to stop+duration.
//	                    Topping up the entry you just finished is what mod is
//	                    for, so a relative timesign is neither re-anchored to
//	                    now (unlike `add`) nor read as an absolute length.
//	negative (-:20)     the mirror image: the start is kept and the stop moves
//	                    to stop-duration, SHORTENING the entry. Trimming an
//	                    entry that ran shorter than recorded is the correction
//	                    `+` cannot express (see modShift).
//
// setDesc distinguishes an omitted --desc from an explicit empty one, so a
// description can be cleared with --desc "".
//
// Days that are OVER may not be edited: an entry that started on an earlier
// calendar day (in loc), or an edit that would move an entry back before
// today's midnight, is refused with an error wrapping store.ErrEntryTooOld.
// The same failsafe is enforced again inside store.UpdateEntry, so no code path
// can write past days. It is judged against the real clock, never against
// --date, which is exactly why --date cannot name a past day either (see
// resolveDateFlag).
//
// Retiming is refused when the new span would overlap another entry (the entry
// being modified is excluded from the check). The entry is stored dirty so a
// later `tg push` sends it; unless tg is offline the push is attempted
// immediately, best-effort, exactly like `tg add`.
func cmdMod(env *cmdEnv, ref int, timesign, desc string, setDesc bool) error {
	if timesign == "" && !setDesc {
		return errors.New("usage: tg mod [entry-number] [timesign] [--desc TEXT] [--date DATE]")
	}

	e, err := modTarget(env, ref, "modify")
	if err != nil {
		return err
	}
	// Failsafe: history is read-only. Checked here so the refusal is the first
	// thing reported (before any timesign or overlap complaint) and again in
	// store.UpdateEntry, which is the write that must never happen.
	if err := store.CheckEditableDay(e.Start, env.now, env.loc); err != nil {
		return err
	}

	if timesign != "" {
		start, stop, err := modSpan(e, timesign, env.now, env.loc)
		if err != nil {
			return err
		}
		if err := store.CheckEditableDay(start, env.now, env.loc); err != nil {
			return err
		}
		// Time is exclusive (see cmdAdd), but the entry may of course keep
		// overlapping itself, so it is excluded from the conflict search.
		clashes, err := env.st.FindOverlappingExcluding(env.ctx, start, stop, e.ID)
		if err != nil {
			return err
		}
		if len(clashes) > 0 {
			return fmt.Errorf("%s-%s overlaps existing entry %s",
				formatClock(start, env.loc), formatClock(stop, env.loc), overlapLabel(clashes[0], env.loc))
		}
		e.Start = start
		e.Stop = &stop
		e.Duration = int64(stop.Sub(start) / time.Second)
	}
	if setDesc {
		e.Description = strings.TrimSpace(desc)
	}

	e.UpdatedAt = env.now
	if err := env.st.UpdateEntry(env.ctx, e, env.now, env.loc); err != nil {
		return err
	}
	renderEntryChange(env.w, "Modified", e, env.now, env.loc)
	env.bestEffortPush()
	return nil
}

// modTarget resolves the entry `tg mod` acts on: the local number ref when it
// is positive, otherwise the last entry (store.LastEntry, the shared
// resolution `tg status` also reports). Both are scoped to ONE calendar day —
// numbers are per-day (see store.EntryByNum) and the last entry is that day's —
// so an unaddressable entry is reported as missing rather than as a refused
// edit.
//
// That day is env.day: today, or the later day --date named, whose entries are
// all "already started" as far as the anchor is concerned (see cmdEnv.day). It
// is also a day mod may write to, since the failsafe only closes days that are
// over (store.CheckEditableDay).
//
// `tg cut` resolves its entry the same way; verb names the action in the
// missing-entry error ("modify", "cut").
func modTarget(env *cmdEnv, ref int, verb string) (store.Entry, error) {
	if ref > 0 {
		return env.st.EntryByNum(env.ctx, ref, env.day)
	}
	last, err := env.st.LastEntry(env.ctx, env.day)
	if err != nil {
		return store.Entry{}, err
	}
	if last == nil {
		return store.Entry{}, fmt.Errorf("no entry tracked %s to %s", env.dayPhrase(), verb)
	}
	return *last, nil
}

// modSpan computes an entry's new [start, stop) from a timesign: an absolute
// sign is resolved on the entry's own calendar day, while a relative (+) or
// negative (-) sign contributes only its duration, which MOVES the entry's stop
// (see modShift).
func modSpan(e store.Entry, timesign string, now time.Time, loc *time.Location) (time.Time, time.Time, error) {
	if timesig.IsRelative(timesign) || timesig.IsNegative(timesign) {
		return modShift(e, timesign, now, loc)
	}
	// e.Start stands in for "now" so the range lands on the entry's day.
	span, err := timesig.ParseAbsolute(timesign, e.Start, loc)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	return span.Start, span.Stop, nil
}

// modShift moves an entry's stop by a signed timesign's duration, keeping the
// start: "+" pushes it later, "-" pulls it back (see cmdMod). The two are
// symmetric, so `tg mod +30` followed by `tg mod -30` is a round trip.
//
// Two shifts are refused rather than guessed at:
//
//   - a RUNNING entry has no stop to move at all;
//   - a subtraction of at least the entry's whole length, which would leave it
//     empty or inside out. An entry always spans some time, and "delete it" is
//     `tg del`, not a mod.
//
// Both name the absolute form, which can retime such an entry outright.
func modShift(e store.Entry, timesign string, now time.Time, loc *time.Location) (time.Time, time.Time, error) {
	shift, err := modShiftDuration(timesign, now, loc)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	if e.Stop == nil {
		verb := "extend"
		if shift < 0 {
			verb = "shorten"
		}
		return time.Time{}, time.Time{}, fmt.Errorf(
			"entry is still running: it has no end time to %s, give an absolute timesign (e.g. 9-10:30) instead", verb)
	}
	stop := e.Stop.Add(shift)
	// Only a subtraction can reach the start; a positive shift always lands
	// after the stop it moved.
	if !stop.After(e.Start) {
		return time.Time{}, time.Time{}, fmt.Errorf(
			"cannot take %s off a %s entry: an entry must keep some length, use `tg del` to remove it or an absolute timesign (e.g. 9-10:30) to retime it",
			formatHM(-shift), formatHM(e.Stop.Sub(e.Start)))
	}
	return e.Start, stop, nil
}

// modShiftDuration reads the DURATION out of a relative or negative timesign and
// returns it signed the way modShift adds it to the entry's stop: positive for
// "+", negative for "-".
//
// mod's unitless shorthand is minutes while the shared parser reads a bare
// number as hours, so a digits-only body is rewritten as ":MM" first: `mod +30`
// and `mod -30` are half an hour, not half a day.
func modShiftDuration(timesign string, now time.Time, loc *time.Location) (time.Duration, error) {
	prefix := timesig.RelativePrefix
	if timesig.IsNegative(timesign) {
		prefix = timesig.NegativePrefix
	}
	raw := strings.TrimSpace(timesign)
	body := strings.TrimSpace(strings.TrimPrefix(raw, prefix))
	if isDigits(body) {
		body = ":" + body
	}
	if prefix == timesig.NegativePrefix {
		return timesig.ParseNegative(prefix + body)
	}
	// The span's own times are irrelevant here (mod never re-anchors to now);
	// only its length is, but the anchored parser is what spells the "+" form's
	// grammar and its error messages.
	span, err := timesig.ParseRelative(prefix+body, now, loc)
	if err != nil {
		return 0, err
	}
	return span.Duration(), nil
}

// cmdDel deletes the entry addressed by the local number ref, resolved on
// today's calendar day (see store.EntryByNum). The deletion is soft: the row is
// marked deleted and dirty so it vanishes from every listing at once and the
// removal can still be pushed to Toggl, which is where the row is finally
// dropped (see togglsync.Push). Unless tg is offline that push is attempted
// immediately, best-effort, exactly like `tg add`.
//
// The deleted entry's number is retired with it: the day's numbering keeps the
// gap instead of shifting every later entry down one.
func cmdDel(env *cmdEnv, ref int) error {
	if ref < 1 {
		return errors.New("usage: tg del <entry-number>")
	}
	e, err := env.st.EntryByNum(env.ctx, ref, env.now)
	if err != nil {
		return err
	}
	if err := env.st.SoftDeleteEntry(env.ctx, e.ID, env.now); err != nil {
		return err
	}
	renderEntryChange(env.w, "Deleted", e, env.now, env.loc)
	env.bestEffortPush()
	return nil
}

// cutMinDuration is the shortest entry `tg cut` leaves behind.
const cutMinDuration = 5 * time.Minute

// cmdCut ends an entry now: its stop becomes now rounded to the NEAREST
// 5-minute wall-clock mark in loc (timesig.Round5; the 2m30s midpoint rounds
// up), so 10:12 ends it at 10:10 and 10:13 at 10:15. Typically that stops a
// timer started elsewhere and pulled since, but a finished entry is cut the
// same way, its stop moved to the mark whether that shortens or extends it.
//
// ref selects the entry exactly as `tg mod` does (modTarget): its number on
// today's listing, or 0 meaning the last entry (store.LastEntry, what `tg
// status` reports). There is no --date: "now" only exists today. An entry
// numbered explicitly that has not started yet is refused, as there is nothing
// of it to cut.
//
// The entry always keeps at least cutMinDuration: when the rounded stop would
// leave it shorter (or at or before its start, e.g. a timer started a minute
// ago), the stop is start+5m instead, which is off a mark when the start is.
//
// Everything else is `tg mod`'s retiming: an entry that started on a day that
// is over is refused (store.CheckEditableDay), a stop that would overlap
// another entry is refused, and the entry is stored dirty with now as its LWW
// clock and pushed best-effort.
func cmdCut(env *cmdEnv, ref int) error {
	e, err := modTarget(env, ref, "cut")
	if err != nil {
		return err
	}
	if err := store.CheckEditableDay(e.Start, env.now, env.loc); err != nil {
		return err
	}
	if e.Start.After(env.now) {
		return fmt.Errorf("entry %s has not started yet: nothing to cut", overlapLabel(e, env.loc))
	}

	stop := timesig.Round5(env.now.In(env.loc))
	if minStop := e.Start.Add(cutMinDuration); stop.Before(minStop) {
		stop = minStop
	}
	clashes, err := env.st.FindOverlappingExcluding(env.ctx, e.Start, stop, e.ID)
	if err != nil {
		return err
	}
	if len(clashes) > 0 {
		return fmt.Errorf("%s-%s overlaps existing entry %s",
			formatClock(e.Start, env.loc), formatClock(stop, env.loc), overlapLabel(clashes[0], env.loc))
	}

	e.Stop = &stop
	e.Duration = int64(stop.Sub(e.Start) / time.Second)
	e.UpdatedAt = env.now
	if err := env.st.UpdateEntry(env.ctx, e, env.now, env.loc); err != nil {
		return err
	}
	renderEntryChange(env.w, "Cut", e, env.now, env.loc)
	env.bestEffortPush()
	return nil
}

// totalRow is one line of `tg total`: the seconds come from the Reports API,
// the display name and project from the local catalog.
type totalRow struct {
	TaskID      int64
	Name        string
	ProjectName string
	Seconds     int64
}

// totalGroup is everything `tg total` reports for ONE task-name fragment: the
// fragment as it was given (empty for the unfiltered listing) and the rows it
// matched, already named and sorted. One group per fragment argument is what
// lets the report show a per-fragment total (see renderTotals).
type totalGroup struct {
	Fragment string
	Rows     []totalRow
}

// cmdTotal reports per-task tracked totals for the date range [since, now]
// (both taken as calendar days in loc). The seconds come from the Reports API
// (see api.SummaryByTask); everything about task identity comes from the local
// catalog: summary rows are joined to cached tasks BY TASK ID. That join is
// what makes fragment matching work at all, since the summary sub-groups
// routinely carry no titles, so matching reported names matched nothing.
//
// Each fragment is a separate task-name search (`tg total login docs` reports
// "login" and "docs" side by side; a multi-word name is one quoted argument,
// `tg total "code review"`), matched against the cached task names by the
// store's own matcher (store.FindTasksByFragment: case-insensitive substring,
// exact name wins). No fragments at all lists every task with tracked time in
// the range. Rows whose task id is not in the local catalog cannot match a
// fragment; unfiltered they are still listed, labelled with whatever title the
// API supplied or `task #<id>`.
//
// A fragment matching several cached tasks totals all of them; first (`-1`)
// narrows EACH fragment to its first candidate (the same ordering
// resolveTaskFragment picks from), so an ambiguous name can be reported on its
// own. Fragments are independent, so a task matched by two of them is listed
// under both; the report's footer still counts it once (see renderTotals).
//
// A fragment matching no cached task fails the whole command, so a typo is
// never mistaken for "no time". A fragment whose tasks have nothing tracked in
// the range is different: among several fragments it is kept as an empty group
// (its header reads 0h00m), so a batch of tasks can be summed without first
// weeding out the untracked ones. Only when NO fragment has tracked time —
// including the single-fragment case — is that an error.
//
// The window defaults to the last three months (see runTotal/resolveTotalSince)
// and can be overridden with `--since` or narrowed to the current calendar
// month with `--this-month`/`-m`.
//
// projectID, when non-nil, limits the report to a single project (the
// --project/-p flag, resolved by resolveTotalProject from a name fragment or an
// id exactly as `tg update` resolves its project). It is passed to the Reports
// API's project_ids filter, so an omitted flag leaves the report unscoped and
// its behavior unchanged. TOGGL_PROJECT_ID is deliberately NOT consulted: the
// flag is the only way to scope `tg total`.
func cmdTotal(env *cmdEnv, first bool, fragments []string, projectID *int64, since time.Time, jsonOut bool) error {
	c, err := env.client()
	if err != nil {
		return err
	}
	// Blank positionals (`tg total ""`) carry no search intent, so they are
	// dropped instead of turning into a match-everything fragment.
	frags := make([]string, 0, len(fragments))
	for _, f := range fragments {
		if f = strings.TrimSpace(f); f != "" {
			frags = append(frags, f)
		}
	}

	// `tg total` reports the current user's own time, not the whole
	// workspace's, so the summary is filtered by the authenticated user id.
	// It is normally cached in the config (see cmdAuth); a config written
	// before it was cached carries 0, so it is discovered from GET /me here.
	userID, err := env.currentUserID()
	if err != nil {
		return err
	}

	// The report is scoped to one project only when --project resolved to one;
	// a nil projectID sends no project filter, so the report spans every
	// project exactly as it always did.
	var pid int64
	if projectID != nil {
		pid = *projectID
	}

	startDate := since.In(env.loc).Format(dateLayout)
	endDate := env.now.In(env.loc).Format(dateLayout)
	rows, err := c.SummaryByTask(env.ctx, env.workspaceID, userID, pid, startDate, endDate)
	if err != nil {
		return fmt.Errorf("fetch totals for %s..%s: %w", startDate, endDate, err)
	}

	// Catalog lookup for display: inactive tasks are included so a row for an
	// archived task still gets a name, and ListTasks joins the project name.
	catalog, err := env.st.ListTasks(env.ctx, true, nil)
	if err != nil {
		return err
	}
	byID := make(map[int64]store.Task, len(catalog))
	for _, t := range catalog {
		byID[t.ID] = t
	}

	var groups []totalGroup
	if len(frags) == 0 {
		out := totalRowsFor(rows, byID, nil)
		if len(out) == 0 {
			return fmt.Errorf("no tracked time in %s..%s", startDate, endDate)
		}
		groups = []totalGroup{{Rows: out}}
	}
	for _, fragment := range frags {
		// Fragment matching happens on the local catalog (never on report
		// titles); the resulting task ids are what filters the summary rows.
		matched, err := env.st.FindTasksByFragment(env.ctx, fragment, nil)
		if err != nil {
			return err
		}
		if len(matched) == 0 {
			return fmt.Errorf("no task matches %q", fragment)
		}
		if first {
			matched = matched[:1]
		}
		keep := make(map[int64]bool, len(matched))
		for _, t := range matched {
			keep[t.ID] = true
		}
		groups = append(groups, totalGroup{Fragment: fragment, Rows: totalRowsFor(rows, byID, keep)})
	}
	if len(frags) > 0 && len(distinctTotalRows(groups)) == 0 {
		quoted := make([]string, len(frags))
		for i, f := range frags {
			quoted[i] = fmt.Sprintf("%q", f)
		}
		return fmt.Errorf("no tracked time for %s in %s..%s", strings.Join(quoted, ", "), startDate, endDate)
	}

	if jsonOut {
		return renderTotalsJSON(env.w, groups)
	}
	renderTotals(env.w, groups)
	return nil
}

// totalRowsFor turns the Reports API's summary rows into report lines: rows
// whose task id is not in keep are dropped (a nil keep keeps everything, which
// is the unfiltered listing), and each kept row is named from the local catalog
// byID, falling back to the title the API supplied or `task #<id>`.
func totalRowsFor(rows []api.SummaryTask, byID map[int64]store.Task, keep map[int64]bool) []totalRow {
	var out []totalRow
	for _, r := range rows {
		if keep != nil && !keep[r.TaskID] {
			continue
		}
		row := totalRow{TaskID: r.TaskID, Name: r.Name, Seconds: r.Seconds}
		if t, ok := byID[r.TaskID]; ok {
			row.Name = t.Name
			row.ProjectName = t.ProjectName
		} else if row.Name == "" {
			row.Name = fmt.Sprintf("task #%d", r.TaskID)
		}
		out = append(out, row)
	}
	sortTotalRows(out)
	return out
}

// sortTotalRows orders report lines by task name, then by task id so tasks
// sharing a name still list in a stable order.
func sortTotalRows(rows []totalRow) {
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Name != rows[j].Name {
			return rows[i].Name < rows[j].Name
		}
		return rows[i].TaskID < rows[j].TaskID
	})
}

// distinctTotalRows flattens the fragment groups into the report's task list:
// every distinct task once, in the same name order the groups use. Fragments
// are independent searches and may overlap (both "write" and "docs" match
// "Write docs"), so this is what keeps the overall total from counting a task
// twice just because two fragments found it.
func distinctTotalRows(groups []totalGroup) []totalRow {
	var out []totalRow
	seen := map[int64]bool{}
	for _, g := range groups {
		for _, r := range g.Rows {
			if seen[r.TaskID] {
				continue
			}
			seen[r.TaskID] = true
			out = append(out, r)
		}
	}
	sortTotalRows(out)
	return out
}

// dailyRow is one line of `tg daily`: a calendar day with everything tracked on
// it. Day is midnight of that day in the reporting location, Tracked is the sum
// of the day's entry durations (live elapsed for a running one, see
// displayDuration) and Running records that one of them has not stopped yet, so
// the total is still growing.
type dailyRow struct {
	Day     time.Time
	Tracked time.Duration
	Running bool
}

// cmdDaily reports tracked time per calendar day for the CURRENT month: the
// window is [first of now's month, first of next month) in loc, so the listing
// covers the whole month regardless of how far into it now is. Everything comes
// from the local store (store.EntriesBetween) — daily never talks to Toggl, so
// run `tg pull` first if remote days are missing.
//
// Only days that actually have entries get a line: a month is listed as the
// days you worked, not as 30 rows most of which are empty. That is also what
// makes the footer's target meaningful, since it is targetHours multiplied by
// the number of LISTED days (weekends and days off never count against you).
//
// targetHours is the target number of hours per day (`-t`/`--target`, default
// dailyDefaultTarget); each day line and the footer show the signed difference
// between tracked and target time (see formatOvertime). A zero target is
// allowed and simply makes every overtime figure equal the tracked time; a
// negative one is a usage error.
//
// A running entry contributes its live elapsed time, exactly as `tg today` and
// `tg status` count it, so today's row keeps moving while something runs.
//
// By default only days up to and including today are listed: days booked ahead
// have not been worked yet, so their planned figures are dropped from both the
// listing and the footer's totals (see dropFutureRows). showAll (`-a`/`--all`)
// keeps the whole month, future included, restoring the full-range view.
//
// excludeToday drops today's row (`-n`/`--no-today`): the day still in progress
// is left out of both the listing and the footer's totals, so the report
// answers "how did the days that are already over go?" without today's
// half-finished figure skewing it (see dropTodayRow). The two filters compose:
// `-a -n` shows every day except today.
//
// color enables ANSI styling in the human output (never in JSON): days after
// today (only ever visible under -a) are greyed out, see renderDaily.
func cmdDaily(env *cmdEnv, targetHours float64, excludeToday, showAll, jsonOut, color bool) error {
	if targetHours < 0 {
		return fmt.Errorf("invalid target %g: hours per day must not be negative", targetHours)
	}
	from := startOfMonth(env.now, env.loc)
	to := from.AddDate(0, 1, 0)
	entries, err := env.st.EntriesBetween(env.ctx, from, to)
	if err != nil {
		return err
	}
	rows := groupDaily(entries, env.now, env.loc)
	if !showAll {
		rows = dropFutureRows(rows, env.now, env.loc)
	}
	if excludeToday {
		rows = dropTodayRow(rows, env.now, env.loc)
	}
	target := time.Duration(targetHours * float64(time.Hour))
	if jsonOut {
		return renderDailyJSON(env.w, rows, target, env.loc)
	}
	renderDaily(env.w, rows, env.now, target, env.loc, color)
	return nil
}

// groupDaily folds entries into one row per calendar day in loc, preserving the
// chronological order EntriesBetween returns. Entries are bucketed by the day
// their START falls on, so an entry that crosses midnight counts entirely
// towards the day it began — the same day its per-day number belongs to.
func groupDaily(entries []store.Entry, now time.Time, loc *time.Location) []dailyRow {
	var rows []dailyRow
	for _, e := range entries {
		day := startOfDay(e.Start, loc)
		if n := len(rows); n == 0 || !rows[n-1].Day.Equal(day) {
			rows = append(rows, dailyRow{Day: day})
		}
		r := &rows[len(rows)-1]
		r.Tracked += displayDuration(e, now)
		if e.Stop == nil {
			r.Running = true
		}
	}
	return rows
}

// dropTodayRow removes today's row from a daily listing, backing `tg daily -n`.
// "Today" is a calendar day in loc, matching how every other day in the report
// is reckoned, so the row dropped is the one whose day is now's. Days booked
// ahead (after today) are deliberately kept — `-n` excludes only the day still
// in progress, not the future — and a listing without a today row (nothing
// tracked yet, or today already filtered) is returned unchanged.
func dropTodayRow(rows []dailyRow, now time.Time, loc *time.Location) []dailyRow {
	today := startOfDay(now, loc)
	out := make([]dailyRow, 0, len(rows))
	for _, r := range rows {
		if startOfDay(r.Day, loc).Equal(today) {
			continue
		}
		out = append(out, r)
	}
	return out
}

// dropFutureRows removes days after today from a daily listing, backing the
// default `tg daily` view. "Today" and each row's day are calendar days in loc,
// matching how the rest of the report is reckoned, so only rows strictly after
// today are cut — today itself is kept (drop it with -n). Days booked ahead have
// not been worked yet, so leaving them out keeps their planned figures out of
// both the listing and the footer's totals; `-a`/`--all` skips this filter to
// show the whole month, future included.
func dropFutureRows(rows []dailyRow, now time.Time, loc *time.Location) []dailyRow {
	today := startOfDay(now, loc)
	out := make([]dailyRow, 0, len(rows))
	for _, r := range rows {
		if startOfDay(r.Day, loc).After(today) {
			continue
		}
		out = append(out, r)
	}
	return out
}

// cmdCurrent shows the terse status line: the most recent entry, the idle gap
// between its stop and now, and today's tracked total.
//
// A running entry wins over a newer finished one. tg itself never starts a
// timer, so a running entry can only arrive from a `tg pull` of remote data;
// when one exists it is still what the user is tracking and is reported as
// running, whatever day it began on. Otherwise the entry comes from the shared
// resolution `tg mod` also uses (store.LastEntry): today's newest entry that has
// already started, so a fresh day reports no entry rather than yesterday's, and
// something booked for later today is not mistaken for the last thing tracked.
// The total always covers today only.
func cmdCurrent(env *cmdEnv, jsonOut bool) error {
	last, err := env.st.Running(env.ctx)
	if err != nil {
		return err
	}
	if last == nil {
		if last, err = env.st.LastEntry(env.ctx, env.now); err != nil {
			return err
		}
	}
	dayStart := startOfDay(env.now, env.loc)
	// A calendar day is not always 24 hours long: AddDate walks to the next
	// midnight in loc, so a DST transition day neither leaks an hour of
	// tomorrow into today's total nor drops one of its own (see cmdDaily).
	entries, err := env.st.EntriesBetween(env.ctx, dayStart, dayStart.AddDate(0, 0, 1))
	if err != nil {
		return err
	}
	total, _ := totalDuration(entries, env.now)
	return renderCurrent(env.w, last, total, env.now, env.loc, jsonOut)
}

// cmdToday lists entries for the current day (or the last `days` days). color
// enables ANSI project-color blocks in the human output (never in JSON) and
// should reflect whether w is a terminal.
//
// The number each line leads with is the entry's own persistent per-day number,
// handed out when the entry was inserted (see store.CreateEntry): it restarts
// at 1 every calendar day, never changes, and is never reused, so `tg mod 2` /
// `tg del 3` keep meaning the same entries however often the day is listed.
// Deleting an entry therefore leaves a gap rather than renumbering the rest. A
// multi-day listing groups entries under a date header, since each day carries
// its own 1..N; `mod`/`del` address today's numbers.
func cmdToday(env *cmdEnv, days int, jsonOut, color bool) error {
	if days < 1 {
		days = 1
	}
	dayStart := startOfDay(env.now, env.loc)
	from := dayStart.AddDate(0, 0, -(days - 1))
	// Both bounds are walked by calendar days rather than by 24-hour steps, so
	// the window ends at tomorrow's midnight in loc even on a 23- or 25-hour
	// DST transition day (see cmdCurrent).
	to := dayStart.AddDate(0, 0, 1)

	entries, err := env.st.EntriesBetween(env.ctx, from, to)
	if err != nil {
		return err
	}
	if jsonOut {
		return renderTodayJSON(env.w, entries, env.now)
	}
	renderToday(env.w, entries, env.now, env.loc, color)
	return nil
}

// cmdTasks lists the locally cached task catalog. `--all` includes inactive
// tasks; a non-nil projectID (from TOGGL_PROJECT_ID or the `tg default`
// project, see cmdEnv.scopedProjectID) scopes the listing to one project. Refresh the cache with `tg update`.
func cmdTasks(env *cmdEnv, all bool, projectID *int64, jsonOut bool) error {
	tasks, err := env.st.ListTasks(env.ctx, all, projectID)
	if err != nil {
		return err
	}
	if jsonOut {
		return renderTasksJSON(env.w, tasks)
	}
	renderTasks(env.w, tasks)
	return nil
}

// cmdGrep lists every cached task whose name contains fragment
// (case-insensitive), in the same shape as `tg tasks`. `--all` includes
// inactive tasks and a non-nil projectID (from TOGGL_PROJECT_ID or the
// `tg default` project) scopes the search to one project, exactly like cmdTasks.
//
// Unlike the fragment matching used by `add`/`total`
// (store.FindTasksByFragment), grep never lets an exact name win over the
// substring matches: the point of the command is to SEE every candidate, so a
// task named "Fix" must not hide "Fix login bug". Ordering is the catalog's
// (project, then task name).
//
// An empty fragment is a usage error rather than "list everything" (that is
// what `tg tasks` is for), and finding nothing is an error too, so grep exits
// non-zero when there is no match.
//
// first (`-1`) cuts the listing down to its first line, mirroring the flag the
// other fragment-taking commands accept. The candidate is grep's own first one
// (catalog order, no exact-name precedence), so it is not necessarily the task
// `tg add -1` would pick with the same fragment.
func cmdGrep(env *cmdEnv, all bool, projectID *int64, first bool, fragment string, jsonOut bool) error {
	fragment = strings.TrimSpace(fragment)
	if fragment == "" {
		return errors.New("usage: tg grep <fragment>")
	}
	tasks, err := env.st.ListTasks(env.ctx, all, projectID)
	if err != nil {
		return err
	}
	matches := grepTasks(tasks, fragment)
	if len(matches) == 0 {
		return fmt.Errorf("no task matches %q; run `tg update` to refresh the catalog", fragment)
	}
	if first {
		matches = matches[:1]
	}
	if jsonOut {
		return renderTasksJSON(env.w, matches)
	}
	renderTasks(env.w, matches)
	return nil
}

// grepTasks filters tasks down to those whose name contains fragment,
// case-insensitively, preserving the input order (see cmdGrep).
func grepTasks(tasks []store.Task, fragment string) []store.Task {
	frag := strings.ToLower(strings.TrimSpace(fragment))
	if frag == "" {
		return nil
	}
	var out []store.Task
	for _, t := range tasks {
		if strings.Contains(strings.ToLower(t.Name), frag) {
			out = append(out, t)
		}
	}
	return out
}

// cmdProjects lists the locally cached project catalog with ids so the id can
// be exported as TOGGL_PROJECT_ID to scope other commands. `--all` includes
// inactive projects; refresh the cache with `tg update`.
func cmdProjects(env *cmdEnv, all, jsonOut bool) error {
	projects, err := env.st.ListProjects(env.ctx, all)
	if err != nil {
		return err
	}
	if jsonOut {
		return renderProjectsJSON(env.w, projects)
	}
	renderProjects(env.w, projects)
	return nil
}

// cmdUpdate refreshes the local state for a SINGLE project (never the whole
// workspace): its tasks are fetched and upserted, and its recent time entries
// are pulled. The project is chosen by fragment (from the --project/-p flag or
// a positional argument) when given, which must uniquely match a cached project
// name, or match several with first (`-1`) picking the top candidate; otherwise
// it falls back to projectID (from TOGGL_PROJECT_ID, or the `tg default` project
// when that is unset; see cmdEnv.scopedProjectID).
// Refreshing every project at once is intentionally disallowed (see
// resolveUpdateProject).
//
// The project catalog itself is NOT synced here: update never fetches project
// metadata from Toggl. Refresh the catalog with `tg projects update`. (The
// entry pull may still self-heal catalog rows from each entry's meta payload;
// see togglsync's healCatalog.)
//
// The entry pull reconciles everything modified in [since, now] and is scoped
// to the same project, so it is partial and leaves the last_pull watermark
// untouched (see togglsync.Pull): a later `tg pull` still sees every other
// project's changes. runUpdate derives since from --days/-n, which defaults to
// one day back (see resolveUpdateSince).
//
// The command is quiet: in human mode it prints nothing at all (no progress or
// summary lines) and reports only errors. Machine-readable output is still
// available via --json.
func cmdUpdate(env *cmdEnv, projectID *int64, first bool, fragment string, since time.Time, all, jsonOut bool) error {
	c, err := env.client()
	if err != nil {
		return err
	}
	pid, err := resolveUpdateProject(env.ctx, env.st, projectID, fragment, first)
	if err != nil {
		return err
	}
	tasks, err := c.ProjectTasks(env.ctx, env.workspaceID, *pid, all)
	if err != nil {
		return fmt.Errorf("fetch tasks of project %d: %w", *pid, err)
	}
	if err := env.st.ReplaceProjectTasks(env.ctx, *pid, toStoreTasks(tasks)); err != nil {
		return err
	}
	entries, err := togglsync.Pull(env.ctx, env.st, c, pid, since, env.now, false)
	if err != nil {
		return err
	}

	if jsonOut {
		// The name comes from the local catalog (looked up after the pull so a
		// row healed by it is visible) and is empty for a project that is not
		// cached yet, e.g. an uncached TOGGL_PROJECT_ID.
		name, err := projectName(env.ctx, env.st, *pid)
		if err != nil {
			return err
		}
		return writeJSON(env.w, map[string]any{
			"project": name,
			"tasks":   len(tasks),
			"entries": entries,
		})
	}
	return nil
}

// cmdUpdateProjects backs `tg projects update`. It syncs the WHOLE workspace
// project catalog: every available
// project is fetched from Toggl and upserted into the local store. Unlike
// cmdUpdate (which is deliberately scoped to a single project), this walks the
// entire workspace, but it never fetches tasks — refresh a project's tasks with
// `tg update`. `--all` includes inactive projects.
func cmdUpdateProjects(env *cmdEnv, all, jsonOut bool) error {
	c, err := env.client()
	if err != nil {
		return err
	}
	// Progress line goes to the writer only in human mode; under --json it is
	// suppressed so the JSON output stays clean (see cmdUpdate).
	if !jsonOut {
		fmt.Fprintln(env.w, "Fetching projects...")
	}
	projects, err := c.Projects(env.ctx, env.workspaceID, all)
	if err != nil {
		return fmt.Errorf("fetch projects: %w", err)
	}
	for _, p := range projects {
		if err := env.st.PutProject(env.ctx, toStoreProject(p)); err != nil {
			return err
		}
	}
	if jsonOut {
		return writeJSON(env.w, map[string]any{"projects": len(projects)})
	}
	fmt.Fprintf(env.w, "Updated project catalog: %d projects.\n", len(projects))
	return nil
}

// cmdPush sends dirty local entries to Toggl.
//
// Entries Toggl refuses do not abort the push (see togglsync.Push): the rest of
// the queue is still sent, so the summary is printed either way and the
// rejections are reported afterwards — as the command's error, so the exit
// status still says something went wrong, and under --json as the result's
// "failed" list. Anything else (a store failure, a cancelled context) is fatal
// and reported on its own.
func cmdPush(env *cmdEnv, jsonOut bool) error {
	c, err := env.client()
	if err != nil {
		return err
	}
	res, pushErr := togglsync.Push(env.ctx, env.st, c, env.now)
	var failures *togglsync.PushError
	if pushErr != nil && !errors.As(pushErr, &failures) {
		return pushErr
	}
	if jsonOut {
		if err := writeJSON(env.w, res); err != nil {
			return err
		}
		return pushErr
	}
	fmt.Fprintf(env.w, "Pushed: %d created, %d updated, %d deleted.\n", res.Created, res.Updated, res.Deleted)
	return pushErr
}

// cmdPull reconciles remote entries into the local store (LWW). With no project
// argument it pulls EVERY project's entries in a single pass. Unlike
// start/tasks/update, `tg pull` deliberately ignores TOGGL_PROJECT_ID: scoping
// happens only via an explicit project-name fragment that uniquely matches a
// cached project (or matches several with first, `-1`, taking the top
// candidate), and such a scoped (partial) pull leaves the last_pull watermark
// untouched.
//
// The time window is the caller's: runPull defaults it to today and widens it
// to the current month under --all/-a (see resolvePullSince). A window that
// does not reach back to the watermark is partial too and leaves it untouched
// (see togglsync.Pull).
func cmdPull(env *cmdEnv, first bool, fragment string, since time.Time, force, jsonOut bool) error {
	c, err := env.client()
	if err != nil {
		return err
	}
	pid, err := resolvePullScope(env.ctx, env.st, fragment, first)
	if err != nil {
		return err
	}
	res, err := togglsync.Pull(env.ctx, env.st, c, pid, since, env.now, force)
	if err != nil {
		return err
	}
	if jsonOut {
		return writeJSON(env.w, res)
	}
	fmt.Fprintf(env.w, "Pulled: %d inserted, %d updated, %d deleted, %d skipped.\n",
		res.Inserted, res.Updated, res.Deleted, res.Skipped)
	return nil
}

// firstMatchHint closes every ambiguous-fragment error: refining the fragment
// is one way out, `-1` (see the first parameter threaded through the resolvers
// below) is the other, so the flag is advertised where it is needed.
const firstMatchHint = "pass -1 to use the first match"

// resolveTaskFragment resolves a task-name fragment to the single cached task a
// command should act on, optionally scoped to projectID (from TOGGL_PROJECT_ID,
// the `tg default` project, or an explicit project argument). Matching is the store's
// (store.FindTasksByFragment: case-insensitive substring, an exact name winning
// over mere substrings), and the candidates are ordered as candidateList prints
// them, so "the first match" means the first line of the ambiguity error.
//
// A fragment matching several tasks is an error listing the candidates, unless
// first (the `-1` flag) is set: then the top candidate is taken, which is how
// two identically named tasks in different projects are disambiguated without
// reaching for TOGGL_PROJECT_ID. No match is always an error, since there is
// nothing to pick.
func resolveTaskFragment(ctx context.Context, st *store.Store, fragment string, projectID *int64, first bool) (store.Task, error) {
	tasks, err := st.FindTasksByFragment(ctx, fragment, projectID)
	if err != nil {
		return store.Task{}, err
	}
	switch {
	case len(tasks) == 0:
		return store.Task{}, fmt.Errorf("no task matches %q; run `tg update` to refresh the catalog", fragment)
	case len(tasks) == 1, first:
		return tasks[0], nil
	default:
		return store.Task{}, fmt.Errorf("multiple tasks match %q:\n%s%s",
			fragment, candidateList(labelCandidates(ctx, st, tasks)), firstMatchHint)
	}
}

// labelCandidates fills in the candidates' project names for the ambiguity
// error: task matching runs on a name-only query (store.FindTasksByFragment
// does not join projects), yet the projects are precisely what distinguishes
// two tasks sharing a name — the case `-1` exists for. A lookup that fails is
// ignored rather than replacing the ambiguity report with a database error: the
// candidate then simply keeps its bare name.
func labelCandidates(ctx context.Context, st *store.Store, tasks []store.Task) []store.Task {
	out := make([]store.Task, len(tasks))
	copy(out, tasks)
	for i := range out {
		if out[i].ProjectName != "" {
			continue
		}
		if name, err := projectName(ctx, st, out[i].ProjectID); err == nil {
			out[i].ProjectName = name
		}
	}
	return out
}

// resolveCachedProject resolves an optional env project id or a project-name
// fragment to exactly one cached project id. An explicitly named project (a
// --project flag or positional argument) takes priority over projectID
// (TOGGL_PROJECT_ID), so the env id is only the fallback when no project is
// named: a non-blank fragment must resolve to exactly one cached project (none
// -> error + noMatchHint; many -> error listing candidates, unless first, the
// `-1` flag, takes the top candidate, exactly as resolveTaskFragment does for
// tasks), and a blank one falls back to projectID, or to emptyErr when that is
// nil too. This is the shared machinery that keeps `add`, `pull`, and `update`
// scoped to a single project rather than the whole workspace.
func resolveCachedProject(ctx context.Context, st *store.Store, projectID *int64, fragment string, first bool, emptyErr error, noMatchHint string) (*int64, error) {
	fragment = strings.TrimSpace(fragment)
	if fragment == "" {
		if projectID != nil {
			return projectID, nil
		}
		return nil, emptyErr
	}
	projects, err := st.FindProjectsByFragment(ctx, fragment)
	if err != nil {
		return nil, err
	}
	switch {
	case len(projects) == 0:
		return nil, fmt.Errorf("no project matches %q%s", fragment, noMatchHint)
	case len(projects) == 1, first:
		id := projects[0].ID
		return &id, nil
	default:
		return nil, fmt.Errorf("multiple projects match %q:\n%s%s",
			fragment, projectCandidateList(projects), firstMatchHint)
	}
}

// resolvePullScope decides which project(s) `tg pull` reconciles from its
// optional project-name argument. A nil result means "all projects", which is
// the default when no argument is given. TOGGL_PROJECT_ID is intentionally NOT
// consulted here, so pull spans every project unless a name is given
// explicitly. Otherwise the pull is scoped to exactly one cached project (see
// resolvePullProject), with first (`-1`) resolving an ambiguous name.
func resolvePullScope(ctx context.Context, st *store.Store, fragment string, first bool) (*int64, error) {
	if strings.TrimSpace(fragment) == "" {
		return nil, nil // no argument -> pull every project
	}
	return resolvePullProject(ctx, st, fragment, first)
}

// resolvePullProject resolves the single-project scope requested by `tg pull`'s
// explicit project-name argument; see resolveCachedProject. The unscoped "pull
// all projects" case is handled earlier by resolvePullScope. Unlike other
// commands, pull never falls back to TOGGL_PROJECT_ID.
func resolvePullProject(ctx context.Context, st *store.Store, fragment string, first bool) (*int64, error) {
	return resolveCachedProject(ctx, st, nil, fragment, first,
		errors.New("pull requires a project-name argument"),
		"; run `tg update` to refresh the catalog")
}

// resolveUpdateProject decides which single project `tg update` refreshes. An
// explicit project name (the --project/-p flag or a positional argument) takes
// priority and must uniquely match a cached project (or name several with `-1`
// set, which takes the first); when none is given TOGGL_PROJECT_ID is the
// fallback. This keeps update from ever refreshing every project at once.
func resolveUpdateProject(ctx context.Context, st *store.Store, projectID *int64, fragment string, first bool) (*int64, error) {
	return resolveCachedProject(ctx, st, projectID, fragment, first,
		errors.New("update requires a project-name argument (or set TOGGL_PROJECT_ID, or a default with `tg default`)"),
		"; set TOGGL_PROJECT_ID to its id to update a project not yet cached")
}

// resolveTotalProject resolves `tg total`'s optional --project/-p fragment to
// the single cached project the report is scoped to; see resolveCachedProject.
// It is called only when a fragment is given, so the empty-fragment error is
// never hit in practice; total never falls back to TOGGL_PROJECT_ID, so the env
// id is not passed through and an omitted flag leaves the report unscoped.
func resolveTotalProject(ctx context.Context, st *store.Store, fragment string, first bool) (*int64, error) {
	return resolveCachedProject(ctx, st, nil, fragment, first,
		errors.New("total --project requires a project-name argument"),
		"; run `tg update` to refresh the catalog")
}

// resolveAddProject resolves the project-name argument accepted by the 2-fragment
// form of `tg add` (`tg add <timesign> <project> <task>`) to exactly one cached
// project id, so the task search can be scoped to it. first (`-1`) applies to
// this fragment as well as to the task one, so an ambiguous pair is resolved in
// one go.
func resolveAddProject(ctx context.Context, st *store.Store, fragment string, first bool) (*int64, error) {
	return resolveCachedProject(ctx, st, nil, fragment, first,
		errors.New(addUsage),
		"; run `tg update` to refresh the catalog")
}

// resolveDefaultProject resolves `tg default`'s project fragment to exactly one
// cached project id; see resolveCachedProject. Like `total -p` it never falls
// back to TOGGL_PROJECT_ID (no env id is passed through): the stored default is
// what is being chosen here, so the env var has no say in which project it is.
// runDefault only calls it with a non-blank fragment, so the empty-fragment
// error is a safety net rather than a reachable message.
func resolveDefaultProject(ctx context.Context, st *store.Store, fragment string, first bool) (*int64, error) {
	return resolveCachedProject(ctx, st, nil, fragment, first,
		errors.New("default requires a project-name argument"),
		"; run `tg projects update` to refresh the project catalog")
}

// cmdDefault shows, sets or clears the global default project: the project the
// scoped commands (`add`, `tasks`, `grep`, `update`) fall back to whenever
// TOGGL_PROJECT_ID is unset (see cmdEnv.scopedProjectID).
//
//   - a non-blank fragment resolves against the cached catalog exactly like
//     `tg update`'s project (first, the `-1` flag, picks the top candidate of
//     an ambiguous one) and stores the project's id, plus its name for display;
//   - clear (--clear) removes the stored default;
//   - neither just reports the current default.
//
// Every form ends by reporting the resulting default, and when TOGGL_PROJECT_ID
// is set the human output says so, since the env var then overrides the stored
// project and the default would otherwise look like it is in effect when it is
// not.
//
// The config is read fresh here rather than taken from env, which carries only
// the parts of it commands consume: this is a read-modify-write of config.json,
// so the credentials it holds are written back untouched. With no config yet
// (before `tg auth`) a token-less one is created: pinning a project is a purely
// local setting, and withEnv treats a config with no token as offline. Clearing
// a default that is not set writes nothing.
func cmdDefault(env *cmdEnv, fragment string, first, clear, jsonOut bool) error {
	cfg, err := optionalConfig()
	if err != nil {
		return err
	}
	if cfg == nil {
		cfg = &config.Config{}
	}
	switch {
	case clear:
		if cfg.DefaultProjectID == 0 && cfg.DefaultProjectName == "" {
			break
		}
		cfg.DefaultProjectID, cfg.DefaultProjectName = 0, ""
		if err := cfg.Save(); err != nil {
			return fmt.Errorf("save config: %w", err)
		}
	case strings.TrimSpace(fragment) != "":
		id, err := resolveDefaultProject(env.ctx, env.st, fragment, first)
		if err != nil {
			return err
		}
		name, err := projectName(env.ctx, env.st, *id)
		if err != nil {
			return err
		}
		cfg.DefaultProjectID, cfg.DefaultProjectName = *id, name
		if err := cfg.Save(); err != nil {
			return fmt.Errorf("save config: %w", err)
		}
	}
	if jsonOut {
		return renderDefaultJSON(env.w, cfg.DefaultProjectID, cfg.DefaultProjectName)
	}
	renderDefault(env.w, cfg.DefaultProjectID, cfg.DefaultProjectName)
	// The override notice only makes sense when there is a default to
	// override. A malformed TOGGL_PROJECT_ID is reported too: the scoped
	// commands fail on it rather than falling back, so the default is not in
	// effect then either.
	if cfg.DefaultProjectID != 0 {
		envID, envErr := projectIDFromEnv()
		switch {
		case envErr != nil:
			fmt.Fprintf(env.w, "note: %v; the scoped commands fail until it is fixed or unset\n", envErr)
		case envID != nil:
			fmt.Fprintf(env.w, "note: TOGGL_PROJECT_ID=%d is set and takes precedence over the default\n", *envID)
		}
	}
	return nil
}

// cmdAuth acquires a token (via tokenSource), verifies it against GET /me, and
// on success writes config.json. Nothing is written on an invalid token.
//
// Re-authenticating replaces the credentials but keeps a `tg default` project
// already stored: the default is a preference, not part of the credentials, and
// running `tg auth` again (a rotated token, say) should not silently unscope
// every later `tg add`. A config that cannot be loaded is simply replaced, since
// writing a fresh one is exactly how `tg auth` repairs it.
func cmdAuth(ctx context.Context, w io.Writer, tokenSource func() (string, error), newClient func(token string) *api.Client) error {
	token, err := tokenSource()
	if err != nil {
		return err
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return errors.New("no API token provided")
	}

	me, err := newClient(token).Me(ctx)
	if err != nil {
		// Toggl answers bad credentials with either status depending on the
		// endpoint and the token's shape, so both mean "this token is no good"
		// here even though they are distinct errors elsewhere.
		if errors.Is(err, api.ErrUnauthorized) || errors.Is(err, api.ErrForbidden) {
			return errors.New("authentication failed: invalid token (nothing written)")
		}
		return err
	}

	cfg := &config.Config{APIToken: token, WorkspaceID: me.DefaultWorkspaceID, UserID: me.ID}
	if prev, err := config.Load(); err == nil {
		cfg.DefaultProjectID, cfg.DefaultProjectName = prev.DefaultProjectID, prev.DefaultProjectName
	}
	if err := cfg.Save(); err != nil {
		return fmt.Errorf("save config: %w", err)
	}
	name := me.Fullname
	if name == "" {
		name = me.Email
	}
	fmt.Fprintf(w, "Authenticated as %s (workspace %d).\n", name, me.DefaultWorkspaceID)
	return nil
}

// projectName returns the cached project's name, or "" when the project is not
// in the local catalog yet (e.g. an id that has never been cached).
func projectName(ctx context.Context, st *store.Store, projectID int64) (string, error) {
	p, err := st.ProjectByID(ctx, projectID)
	if err != nil {
		return "", err
	}
	if p == nil {
		return "", nil
	}
	return p.Name, nil
}

// projectBillable reports whether the cached project is billable, defaulting to
// false when the project is not in the local catalog yet (e.g. before the first
// `tg update`).
func projectBillable(ctx context.Context, st *store.Store, projectID int64) (bool, error) {
	p, err := st.ProjectByID(ctx, projectID)
	if err != nil {
		return false, err
	}
	if p == nil {
		return false, nil
	}
	return p.Billable, nil
}

// startOfDay returns midnight of t's calendar day in loc.
func startOfDay(t time.Time, loc *time.Location) time.Time {
	t = t.In(loc)
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, loc)
}

// endOfDay returns the last whole second of t's calendar day in loc (23:59:59
// local time). It is the instant --date anchors a moved day at, chosen so every
// entry on that day counts as already started (see resolveDateFlag), and so is
// the mirror of startOfDay rather than a "start plus 24h": the next midnight is
// reached with AddDate, which keeps the result inside the day on a 23- or
// 25-hour DST transition day. Seconds are the resolution entry timestamps are
// stored at, so a whole second is as fine as the anchor needs to be.
func endOfDay(t time.Time, loc *time.Location) time.Time {
	return startOfDay(t, loc).AddDate(0, 0, 1).Add(-time.Second)
}

// sameDay reports whether a and b fall on the same calendar day in loc, which
// is what "today" means everywhere in tg: a day in the local calendar, not a
// 24-hour window and not a UTC date.
func sameDay(a, b time.Time, loc *time.Location) bool {
	return startOfDay(a, loc).Equal(startOfDay(b, loc))
}

// startOfMonth returns midnight of the first day of t's calendar month in loc.
func startOfMonth(t time.Time, loc *time.Location) time.Time {
	t = t.In(loc)
	return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, loc)
}

func toStoreProject(p api.Project) store.Project {
	return store.Project{
		ID: p.ID, WorkspaceID: p.WorkspaceID, Name: p.Name,
		Color: p.Color, ClientName: p.ClientName, Active: p.Active,
		Billable: p.Billable, At: p.At,
	}
}

func toStoreTasks(ts []api.Task) []store.Task {
	out := make([]store.Task, len(ts))
	for i, t := range ts {
		out[i] = store.Task{
			ID: t.ID, WorkspaceID: t.WorkspaceID, ProjectID: t.ProjectID,
			Name: t.Name, Active: t.Active, At: t.At,
		}
	}
	return out
}
