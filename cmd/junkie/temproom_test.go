package main

import (
	"bytes"
	"context"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func makeTempRoom(t *testing.T, a *app, creator user) room {
	t.Helper()
	rm := makeRoom(t, a, creator)
	if _, err := a.db.Exec(context.Background(), `UPDATE rooms SET ephemeral = true WHERE id = $1`, rm.ID); err != nil {
		t.Fatal(err)
	}
	rm, _ = a.findRoom(context.Background(), rm.Code)
	return rm
}

// A normal room's focus block is closed; a temporary room's is the whole
// point of sharing it while it runs.
func TestTemporaryRoomsCanBeJoinedMidSession(t *testing.T) {
	a := newTestApp(t)
	host := makeUser(t, a, "Host")
	viewer := makeUser(t, a, "Viewer")
	ctx := context.Background()

	normal := makeRoom(t, a, host)
	a.addRoomMember(ctx, normal.ID, viewer.ID)
	if _, err := a.startRoomTimer(ctx, normal, host.ID, normal.FocusMinutes); err != nil {
		t.Fatal(err)
	}
	// Skip the lobby so the run is genuinely in focus.
	if _, err := a.db.Exec(ctx,
		`UPDATE timer_runs SET phase = 'focus', phase_started_at = now(), phase_ends_at = now() + interval '30 minutes'
		 WHERE room_id = $1 AND ended_at IS NULL`, normal.ID); err != nil {
		t.Fatal(err)
	}
	if _, outcome, err := a.joinTimer(ctx, normal, viewer.ID); err != nil {
		t.Fatal(err)
	} else if outcome != joinedQueuedBreak {
		t.Errorf("normal room outcome = %v, want the viewer queued for the break", outcome)
	}

	temp := makeTempRoom(t, a, host)
	a.addRoomMember(ctx, temp.ID, viewer.ID)
	if _, err := a.startRoomTimer(ctx, temp, host.ID, temp.FocusMinutes); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.Exec(ctx,
		`UPDATE timer_runs SET phase = 'focus', phase_started_at = now(), phase_ends_at = now() + interval '30 minutes'
		 WHERE room_id = $1 AND ended_at IS NULL`, temp.ID); err != nil {
		t.Fatal(err)
	}
	if _, outcome, err := a.joinTimer(ctx, temp, viewer.ID); err != nil {
		t.Fatal(err)
	} else if outcome != joinedNow {
		t.Errorf("temporary room outcome = %v, want the viewer straight in", outcome)
	}
	timer, err := a.activeTimer(ctx, temp.ID, viewer.ID)
	if err != nil || timer == nil || !timer.Participant {
		t.Fatalf("viewer is not in the run: %v %+v", err, timer)
	}
}

// Someone who walks in halfway is credited for the half they were there for,
// not the whole session.
//
// The participants are seated directly rather than through joinTimer, because
// joinTimer normalizes the run -- which would complete the session, and
// credit it, before the arrival times under test were set.
func TestMidSessionJoinerIsCreditedOnlyFromWhenTheyArrived(t *testing.T) {
	a := newTestApp(t)
	host := makeUser(t, a, "Host")
	late := makeUser(t, a, "Late")
	ctx := context.Background()
	rm := makeTempRoom(t, a, host)
	if _, err := a.startRoomTimer(ctx, rm, host.ID, 60); err != nil {
		t.Fatal(err)
	}
	var runID string
	if err := a.db.QueryRow(ctx, `
		UPDATE timer_runs SET phase = 'focus', phase_started_at = now() - interval '60 minutes',
			phase_ends_at = now() - interval '1 second'
		WHERE room_id = $1 AND ended_at IS NULL RETURNING id`, rm.ID).Scan(&runID); err != nil {
		t.Fatal(err)
	}
	// The host has been there the whole hour; the latecomer, the last quarter.
	if _, err := a.db.Exec(ctx, `
		UPDATE timer_participants SET joined_at = now() - interval '60 minutes'
		WHERE timer_run_id = $1 AND user_id = $2`, runID, host.ID); err != nil {
		t.Fatal(err)
	}
	a.addRoomMember(ctx, rm.ID, late.ID)
	if _, err := a.db.Exec(ctx, `
		INSERT INTO timer_participants (timer_run_id, user_id, confirmed_session, joined_at)
		VALUES ($1, $2, 1, now() - interval '15 minutes')`, runID, late.ID); err != nil {
		t.Fatal(err)
	}

	// Completing the session is what credits it.
	if _, transitioned, err := a.normalizeTimer(ctx, rm.ID, host.ID); err != nil {
		t.Fatal(err)
	} else if !transitioned {
		t.Fatal("the session did not complete")
	}

	minutes := func(u user) int {
		var m int
		_ = a.db.QueryRow(ctx, `SELECT COALESCE(SUM(focus_minutes), 0) FROM activity WHERE user_id = $1`, u.ID).Scan(&m)
		return m
	}
	hostMinutes, lateMinutes := minutes(host), minutes(late)
	if hostMinutes < 55 || hostMinutes > 65 {
		t.Errorf("host credited %d minutes, want about 60", hostMinutes)
	}
	if lateMinutes < 10 || lateMinutes > 20 {
		t.Errorf("latecomer credited %d minutes, want about 15", lateMinutes)
	}
	if lateMinutes >= hostMinutes {
		t.Errorf("latecomer (%d) should be credited less than the host (%d)", lateMinutes, hostMinutes)
	}
}

// You set twelve, you're four in, you want ten.
func TestTemporaryRoomSessionsCanBeRetargetedMidRun(t *testing.T) {
	a := newTestApp(t)
	host := makeUser(t, a, "Host")
	ctx := context.Background()
	rm := makeTempRoom(t, a, host)
	if _, err := a.db.Exec(ctx, `UPDATE rooms SET auto_sessions = 12 WHERE id = $1`, rm.ID); err != nil {
		t.Fatal(err)
	}
	rm, _ = a.findRoom(ctx, rm.Code)
	if _, err := a.startRoomTimer(ctx, rm, host.ID, rm.FocusMinutes); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.Exec(ctx,
		`UPDATE timer_runs SET current_session = 4, total_sessions = 12 WHERE room_id = $1 AND ended_at IS NULL`, rm.ID); err != nil {
		t.Fatal(err)
	}

	a.asUser(host)
	if _, errMsg := postRoomAction(t, a, rm.Code, "settings", url.Values{"auto_sessions": {"10"}}); errMsg != "" {
		t.Fatalf("retarget: %s", errMsg)
	}
	var total int
	_ = a.db.QueryRow(ctx, `SELECT total_sessions FROM timer_runs WHERE room_id = $1 AND ended_at IS NULL`, rm.ID).Scan(&total)
	if total != 10 {
		t.Errorf("run is aiming at %d sessions, want 10", total)
	}
	// The room's own setting follows, so the next run starts from what was
	// actually wanted.
	got, _ := a.findRoom(ctx, rm.Code)
	if got.AutoSessions != 10 {
		t.Errorf("room setting = %d, want 10", got.AutoSessions)
	}

	// Aiming below the session already running means "stop after this one".
	if _, errMsg := postRoomAction(t, a, rm.Code, "settings", url.Values{"auto_sessions": {"1"}}); errMsg != "" {
		t.Fatalf("retarget down: %s", errMsg)
	}
	_ = a.db.QueryRow(ctx, `SELECT total_sessions FROM timer_runs WHERE room_id = $1 AND ended_at IS NULL`, rm.ID).Scan(&total)
	if total != 4 {
		t.Errorf("run is aiming at %d, want the session in progress (4)", total)
	}
}

// A normal room's settings are open to every member on purpose. A temporary
// room is joined by whoever has the link, so the one lever it exposes
// mid-run -- the session count -- belongs to whoever started it.
func TestOnlyTheCreatorCanRetargetATemporaryRoom(t *testing.T) {
	a := newTestApp(t)
	host := makeUser(t, a, "Host")
	guest := makeUser(t, a, "Guest")
	ctx := context.Background()
	rm := makeTempRoom(t, a, host)
	if _, err := a.db.Exec(ctx, `UPDATE rooms SET auto_sessions = 6 WHERE id = $1`, rm.ID); err != nil {
		t.Fatal(err)
	}
	rm, _ = a.findRoom(ctx, rm.Code)
	if err := a.addRoomMember(ctx, rm.ID, guest.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.startRoomTimer(ctx, rm, host.ID, rm.FocusMinutes); err != nil {
		t.Fatal(err)
	}

	// A joiner is refused, and nothing moves.
	a.asUser(guest)
	_, errMsg := postRoomAction(t, a, rm.Code, "settings", url.Values{"auto_sessions": {"2"}})
	if errMsg == "" {
		t.Fatal("a joiner changed the room's sessions")
	}
	var total int
	_ = a.db.QueryRow(ctx, `SELECT total_sessions FROM timer_runs WHERE room_id = $1 AND ended_at IS NULL`, rm.ID).Scan(&total)
	if total != 6 {
		t.Errorf("run is aiming at %d after a refused change, want 6", total)
	}

	// The creator is not.
	a.asUser(host)
	if _, errMsg := postRoomAction(t, a, rm.Code, "settings", url.Values{"auto_sessions": {"3"}}); errMsg != "" {
		t.Fatalf("creator was refused: %s", errMsg)
	}
	_ = a.db.QueryRow(ctx, `SELECT total_sessions FROM timer_runs WHERE room_id = $1 AND ended_at IS NULL`, rm.ID).Scan(&total)
	if total != 3 {
		t.Errorf("run is aiming at %d, want 3", total)
	}
}

// Lowering during a break can't drop the session the break leads into:
// break->focus advances unconditionally, so a lower target would only leave
// the run reading "session 4 of 3".
func TestBreakRetargetKeepsTheSessionTheBreakLeadsInto(t *testing.T) {
	a := newTestApp(t)
	host := makeUser(t, a, "Host")
	ctx := context.Background()
	rm := makeTempRoom(t, a, host)
	if _, err := a.startRoomTimer(ctx, rm, host.ID, rm.FocusMinutes); err != nil {
		t.Fatal(err)
	}
	// On the break after session 3 of 6.
	if _, err := a.db.Exec(ctx,
		`UPDATE timer_runs SET phase = 'break', current_session = 3, total_sessions = 6,
		 phase_started_at = now(), phase_ends_at = now() + interval '5 minutes'
		 WHERE room_id = $1 AND ended_at IS NULL`, rm.ID); err != nil {
		t.Fatal(err)
	}

	a.asUser(host)
	// Four is reachable: the break leads into session 4, and the run ends there.
	if _, errMsg := postRoomAction(t, a, rm.Code, "settings", url.Values{"auto_sessions": {"4"}}); errMsg != "" {
		t.Fatalf("retarget to 4: %s", errMsg)
	}
	var total int
	_ = a.db.QueryRow(ctx, `SELECT total_sessions FROM timer_runs WHERE room_id = $1 AND ended_at IS NULL`, rm.ID).Scan(&total)
	if total != 4 {
		t.Errorf("run is aiming at %d sessions, want 4", total)
	}

	// Three is not: session 4 starts regardless when the break ends.
	if _, errMsg := postRoomAction(t, a, rm.Code, "settings", url.Values{"auto_sessions": {"3"}}); errMsg != "" {
		t.Fatalf("retarget to 3: %s", errMsg)
	}
	_ = a.db.QueryRow(ctx, `SELECT total_sessions FROM timer_runs WHERE room_id = $1 AND ended_at IS NULL`, rm.ID).Scan(&total)
	if total != 4 {
		t.Errorf("run is aiming at %d, want the session the break leads into (4)", total)
	}
}

// A normal room's settings still can't move mid-run.
func TestNormalRoomSettingsStayLockedMidRun(t *testing.T) {
	a := newTestApp(t)
	host := makeUser(t, a, "Host")
	ctx := context.Background()
	rm := makeRoom(t, a, host)
	if _, err := a.startRoomTimer(ctx, rm, host.ID, rm.FocusMinutes); err != nil {
		t.Fatal(err)
	}
	a.asUser(host)
	if _, errMsg := postRoomAction(t, a, rm.Code, "settings", url.Values{"auto_sessions": {"2"}}); errMsg == "" {
		t.Fatal("a normal room's settings should be locked while a run is active")
	}
}

// A sound chosen in the creation popup arrives with the room.
func TestTemporaryRoomCanBeCreatedWithItsOwnSound(t *testing.T) {
	a := newTestApp(t)
	host := makeUser(t, a, "Host")

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	mw.WriteField("ephemeral", "1")
	mw.WriteField("focus_minutes", "25")
	mw.WriteField("break_minutes", "5")
	mw.WriteField("auto_sessions", "4")
	part, err := mw.CreateFormFile("sound", "startup.wav")
	if err != nil {
		t.Fatal(err)
	}
	part.Write(wavBytes(2000))
	mw.Close()

	req := httptest.NewRequest(http.MethodPost, "/rooms", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	a.asUser(host).createRoom(rec, req)

	dest := rec.Header().Get("Location")
	if len(dest) < 4 || dest[:3] != "/f/" {
		t.Fatalf("did not land on a temporary room: %q", dest)
	}
	code := dest[3:]
	if strings.Contains(code, "?") {
		t.Fatalf("room created with an error: %s", dest)
	}
	rm, ok := a.findRoom(context.Background(), code)
	if !ok {
		t.Fatal("room not found")
	}
	t.Cleanup(func() {
		_, _ = a.db.Exec(context.Background(), `DELETE FROM rooms WHERE id = $1`, rm.ID)
	})
	var name string
	if err := a.db.QueryRow(context.Background(),
		`SELECT sound_name FROM rooms WHERE id = $1 AND sound IS NOT NULL`, rm.ID).Scan(&name); err != nil {
		t.Fatalf("the room has no sound: %v", err)
	}
	if name != "startup.wav" {
		t.Errorf("stored name = %q, want %q", name, "startup.wav")
	}
}

// The room payload is bounded, so no single room can make it arbitrarily
// large however much its members have written.
func TestRoomTodosAreBounded(t *testing.T) {
	a := newTestApp(t)
	owner := makeUser(t, a, "Owner")
	rm := makeRoom(t, a, owner)
	ctx := context.Background()

	// A few past the limit is enough to prove the LIMIT is applied.
	if _, err := a.db.Exec(ctx, `
		INSERT INTO todos (user_id, room_id, text)
		SELECT $1, $2, 'task ' || g FROM generate_series(1, $3) g`,
		owner.ID, rm.ID, maxRoomTodosServed+25); err != nil {
		t.Fatal(err)
	}
	todos, err := a.roomTodos(ctx, rm.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(todos) != maxRoomTodosServed {
		t.Errorf("served %d todos, want the cap of %d", len(todos), maxRoomTodosServed)
	}
}

// The room switcher lists the temporary rooms you're in while they're alive,
// so one started on a laptop is a tap away on a phone -- and only those: not
// ones you're not in, not ones merely waiting on the abandoned-room sweep,
// and never in the permanent room list the desk and profile read.
func TestTempRoomsForUserListsLiveTemporaryRooms(t *testing.T) {
	a := newTestApp(t)
	host := makeUser(t, a, "Host")
	stranger := makeUser(t, a, "Stranger")
	ctx := context.Background()

	permanent := makeRoom(t, a, host)
	fresh := makeTempRoom(t, a, host)
	running := makeTempRoom(t, a, host)
	stale := makeTempRoom(t, a, host)
	if _, err := a.db.Exec(ctx, `UPDATE rooms SET created_at = now() - interval '3 hours' WHERE id = ANY($1)`,
		[]string{running.ID, stale.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.startRoomTimer(ctx, running, host.ID, running.FocusMinutes); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.Exec(ctx,
		`UPDATE timer_runs SET phase = 'focus', phase_started_at = now(), phase_ends_at = now() + interval '30 minutes'
		 WHERE room_id = $1 AND ended_at IS NULL`, running.ID); err != nil {
		t.Fatal(err)
	}

	got, err := a.tempRoomsForUser(ctx, host.ID)
	if err != nil {
		t.Fatal(err)
	}
	codes := map[string]bool{}
	for _, rm := range got {
		codes[rm.Code] = true
		if !rm.Ephemeral {
			t.Errorf("%s not marked ephemeral", rm.Code)
		}
	}
	if !codes[fresh.Code] || !codes[running.Code] {
		t.Errorf("live temp rooms missing: got %v", codes)
	}
	if codes[stale.Code] || codes[permanent.Code] || len(got) != 2 {
		t.Errorf("got %v, want only %s and %s", codes, fresh.Code, running.Code)
	}

	if others, _ := a.tempRoomsForUser(ctx, stranger.ID); len(others) != 0 {
		t.Errorf("non-member sees %d temp rooms", len(others))
	}
	perm, _ := a.roomsForUser(ctx, host.ID)
	if len(perm) != 1 || perm[0].Code != permanent.Code {
		t.Errorf("permanent room list changed: %v", perm)
	}

	// The drawer's endpoint carries both lists.
	a.currentUserOverride = func(*http.Request) (user, bool) { return host, true }
	req := httptest.NewRequest(http.MethodGet, "/api/rooms", nil)
	rec := httptest.NewRecorder()
	a.apiRooms(rec, req)
	if body := rec.Body.String(); !strings.Contains(body, `"tempRooms"`) || !strings.Contains(body, fresh.Code) {
		t.Errorf("/api/rooms body missing temp rooms: %s", body)
	}
}
