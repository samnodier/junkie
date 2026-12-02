package main

import (
	"encoding/json"
	"fmt"
	"log"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"
)

// The Vue SPA (built from web/ by Vite into static/app/) is cut over one page
// route at a time: a ported route's GET handler serves spaPage instead of the
// legacy Go template. Until the build output exists (npm --prefix web run
// build, or the Docker web-build stage), SPA routes return 404 and every
// legacy route keeps working.

// spaPage serves the SPA's index.html: no-cache + ETag like every other HTML
// response, so deploys propagate immediately.
func (a *app) spaPage(w http.ResponseWriter, r *http.Request) {
	data, err := staticAssets.ReadFile("static/app/index.html")
	if err != nil {
		http.Error(w, "app build missing", http.StatusNotFound)
		return
	}
	serveStatic(w, r, "text/html; charset=utf-8", data)
}

// spaAsset serves the Vite build output under /app/. Filenames are
// content-hashed, so they are safe to cache forever.
func (a *app) spaAsset(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/app/")
	if name == "" || strings.Contains(name, "..") {
		http.NotFound(w, r)
		return
	}
	data, err := staticAssets.ReadFile("static/app/" + name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	contentType := mime.TypeByExtension(path.Ext(name))
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	_, _ = w.Write(data)
}

type apiUser struct {
	ID            string `json:"id"`
	Username      string `json:"username"`
	DisplayName   string `json:"displayName"`
	Role          string `json:"role"`
	HasAvatar     bool   `json:"hasAvatar"`
	AvatarVersion int64  `json:"avatarVersion"`
	// CheckedIn is only set on timer participants: confirmed for the session
	// after the current one (meaningful during breaks in check-in rooms).
	CheckedIn bool `json:"checkedIn,omitempty"`
}

// apiMe reports the current session's user, or user:null for guests. Every
// SPA page loads this first; it is the JSON equivalent of the session lookup
// the Go templates did server-side.
func (a *app) apiMe(w http.ResponseWriter, r *http.Request) {
	var payload struct {
		User *apiUser `json:"user"`
		// Timezone is the zone currently on record for the viewer, so the
		// client can tell whether the browser's differs and only post when it
		// does. Sits beside User rather than inside apiUser, which is also
		// what every other member of a room is serialized to.
		Timezone string `json:"timezone,omitempty"`
	}
	if u, ok := a.currentUser(r); ok {
		payload.User = &apiUser{
			ID:            u.ID,
			Username:      u.Username,
			DisplayName:   u.DisplayName,
			Role:          u.Role,
			HasAvatar:     u.HasAvatar,
			AvatarVersion: u.AvatarVersion,
		}
		payload.Timezone = u.Timezone
	}
	writeJSON(w, payload)
}

// apiSetTimezone records the IANA zone the browser reported, so focus minutes
// land on the day the user actually had. Nothing is asked of anyone: the value
// comes from Intl.DateTimeFormat().resolvedOptions().timeZone. An unrecognised
// zone is rejected rather than stored — every activity query feeds it to AT
// TIME ZONE, so a bad value saved here would break them all later.
func (a *app) apiSetTimezone(w http.ResponseWriter, r *http.Request) {
	u, _ := a.currentUser(r)
	if !a.limiter.allow("tz:"+u.ID, 20, time.Hour) {
		writeJSONError(w, http.StatusTooManyRequests, "Too many timezone updates.")
		return
	}
	tz := strings.TrimSpace(r.FormValue("timezone"))
	if tz == "" || len(tz) > 64 {
		writeJSONError(w, http.StatusBadRequest, "Unknown timezone.")
		return
	}
	// Validate against the very table Postgres resolves AT TIME ZONE from,
	// rather than a Go-side list that could drift from it.
	var known bool
	if err := a.db.QueryRow(r.Context(),
		`SELECT EXISTS(SELECT 1 FROM pg_timezone_names WHERE name = $1)`, tz).Scan(&known); err != nil || !known {
		writeJSONError(w, http.StatusBadRequest, "Unknown timezone.")
		return
	}
	if _, err := a.db.Exec(r.Context(), `UPDATE users SET timezone = $1 WHERE id = $2`, tz, u.ID); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "Could not save your timezone.")
		return
	}
	writeJSON(w, map[string]string{"timezone": tz})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("encode json response: %v", err)
	}
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	w.WriteHeader(status)
	writeJSON(w, map[string]string{"error": msg})
}

// apiAuthContext supplies the auth card's contextual banner (e.g. "Sign in to
// join <room>"), mirroring authBanner for the SPA login page.
func (a *app) apiAuthContext(w http.ResponseWriter, r *http.Request) {
	next := safeNext(r.URL.Query().Get("next"))
	signup := r.URL.Query().Get("mode") == "signup"
	writeJSON(w, map[string]string{"banner": a.authBanner(r, next, signup)})
}

type apiHeatmapCell struct {
	Empty   bool   `json:"empty,omitempty"`
	Date    string `json:"date,omitempty"`
	Minutes int    `json:"minutes"`
	Level   int    `json:"level"`
}

type apiHeatmap struct {
	Cells        []apiHeatmapCell `json:"cells"`
	Months       []map[string]any `json:"months"`
	Weeks        int              `json:"weeks"`
	TotalMinutes int              `json:"totalMinutes"`
}

func heatmapJSON(h heatmapData) apiHeatmap {
	out := apiHeatmap{Weeks: h.Weeks, TotalMinutes: h.TotalMinutes, Months: []map[string]any{}, Cells: []apiHeatmapCell{}}
	for _, m := range h.Months {
		out.Months = append(out.Months, map[string]any{"label": m.Label, "col": m.Col})
	}
	for _, c := range h.Cells {
		out.Cells = append(out.Cells, apiHeatmapCell{Empty: c.Empty, Date: c.Date, Minutes: c.Minutes, Level: c.Level})
	}
	return out
}

// apiProfile feeds the SPA profile page: the same data profilePage passed to
// the template, minus what /api/me already carries.
func (a *app) apiProfile(w http.ResponseWriter, r *http.Request) {
	u, _ := a.currentUser(r)
	rooms, _ := a.roomsForUser(r.Context(), u.ID)
	heat, _ := a.activity(r.Context(), u.ID)
	discordUsername, discordLinked := a.discordLinkForUser(r.Context(), u.ID)
	// Rooms that stand between this account and being deleted, each with the
	// people it could be handed to. Admins come first in the roster, so the
	// natural pick is already at the top of the list.
	owned, _ := a.roomsNeedingDisposition(r.Context(), u.ID)
	ownedOut := make([]map[string]any, 0, len(owned))
	for _, o := range owned {
		candidates := make([]map[string]any, 0, len(o.Members))
		for _, m := range o.Members {
			candidates = append(candidates, map[string]any{
				"id":          m.User.ID,
				"displayName": m.User.DisplayName,
				"admin":       m.IsAdmin(),
			})
		}
		ownedOut = append(ownedOut, map[string]any{
			"code": o.Room.Code, "name": o.Room.Name, "candidates": candidates,
		})
	}
	writeJSON(w, map[string]any{
		"roomsCount": len(rooms),
		"heatmap":    heatmapJSON(heat),
		"discord":    map[string]any{"linked": discordLinked, "username": discordUsername},
		"ownedRooms": ownedOut,
	})
}

type apiTodo struct {
	ID          string `json:"id"`
	Text        string `json:"text"`
	Done        bool   `json:"done"`
	Removed     bool   `json:"removed"`
	UserID      string `json:"userId,omitempty"`
	DisplayName string `json:"displayName,omitempty"`
	ReadOnly    bool   `json:"readOnly,omitempty"`
	// HasAvatar tells the row whether to request a picture; without it the
	// row would have to fetch /avatar/{id} blind and hide the 404 itself.
	HasAvatar     bool  `json:"hasAvatar,omitempty"`
	AvatarVersion int64 `json:"avatarVersion,omitempty"`
}

func apiTodos(todos []todo) []apiTodo {
	out := make([]apiTodo, 0, len(todos))
	for _, t := range todos {
		out = append(out, apiTodo{
			ID: t.ID, Text: t.Text, Done: t.Done, Removed: t.Removed,
			UserID: t.UserID, DisplayName: t.DisplayName, ReadOnly: t.ReadOnly,
			HasAvatar: t.HasAvatar, AvatarVersion: t.AvatarVersion,
		})
	}
	return out
}

func apiUsers(users []user) []apiUser {
	out := make([]apiUser, 0, len(users))
	for _, p := range users {
		out = append(out, apiUser{
			ID: p.ID, Username: p.Username, DisplayName: p.DisplayName,
			HasAvatar: p.HasAvatar, AvatarVersion: p.AvatarVersion,
		})
	}
	return out
}

// apiRoomTimer serializes a room timer run for the SPA: the same fields the
// desk/room templates rendered, including what timerStatus carries for the
// legacy reconcile endpoint.
func apiRoomTimer(timer *timerRun) map[string]any {
	if timer == nil {
		return nil
	}
	seconds := int(time.Until(timer.PhaseEndsAt).Seconds())
	if seconds < 0 {
		seconds = 0
	}
	paused := timer.PausedAt != nil
	if paused && timer.PausedRemainingSeconds != nil {
		seconds = *timer.PausedRemainingSeconds
	}
	participants := apiUsers(timer.Participants)
	for i, p := range timer.Participants {
		participants[i].CheckedIn = p.ConfirmedSession > timer.CurrentSession
	}
	return map[string]any{
		"runId":          timer.ID,
		"phase":          timer.Phase,
		"endsAt":         timer.PhaseEndsAt.UTC().Format(time.RFC3339Nano),
		"secondsLeft":    seconds,
		"focusMinutes":   timer.FocusMinutes,
		"breakMinutes":   timer.BreakMinutes,
		"currentSession": timer.CurrentSession,
		"totalSessions":  timer.TotalSessions,
		"participant":    timer.Participant,
		"checkedIn":      timer.ViewerConfirmedSession > timer.CurrentSession,
		"participants":   participants,
		"paused":         paused,
		"breakPending":   timer.BreakPending(),
		// A stopwatch counts up from startedAt; endsAt is only its ceiling.
		"stopwatch": timer.Stopwatch,
		"startedAt": timer.PhaseStartedAt.UTC().Format(time.RFC3339Nano),
		// Paused at its ceiling, waiting to be continued or stopped; and
		// what it counted in earlier stretches, which the clock adds on.
		"stopwatchPaused":      timer.StopwatchPaused(),
		"stopwatchBaseSeconds": timer.StopwatchBankedSeconds(),
	}
}

// apiRooms lists the caller's rooms for the menu drawer: their permanent rooms
// (for pages that don't already hold them) and, separately, the temporary
// rooms they're in that are still alive. The drawer refetches this every time
// it opens, so a temporary room started on another device shows up there.
func (a *app) apiRooms(w http.ResponseWriter, r *http.Request) {
	u, _ := a.currentUser(r)
	rooms, _ := a.roomsForUser(r.Context(), u.ID)
	temp, _ := a.tempRoomsForUser(r.Context(), u.ID)
	writeJSON(w, map[string]any{"rooms": roomSummaries(rooms), "tempRooms": roomSummaries(temp)})
}

func roomSummaries(rooms []room) []map[string]any {
	out := make([]map[string]any, 0, len(rooms))
	for _, rm := range rooms {
		out = append(out, map[string]any{
			"code":         rm.Code,
			"name":         rm.Name,
			"focusMinutes": rm.FocusMinutes,
			"breakMinutes": rm.BreakMinutes,
			"autoSessions": rm.AutoSessions,
		})
	}
	return out
}

// apiDesk feeds the signed-in SPA desk: solo timer, private todos, and each
// room's grouped todos + timer — the JSON twin of the dashboard handler.
func (a *app) apiDesk(w http.ResponseWriter, r *http.Request) {
	u, _ := a.currentUser(r)
	ctx := r.Context()
	soloTimer, _ := a.normalizeSoloTimer(ctx, u.ID)
	todos, _ := a.personalTodos(ctx, u.ID)
	rooms, _ := a.roomsForUser(ctx, u.ID)

	var solo map[string]any
	if soloTimer != nil {
		seconds := int(time.Until(soloTimer.PhaseEndsAt).Seconds())
		if seconds < 0 {
			seconds = 0
		}
		solo = map[string]any{
			"phase":                soloTimer.Phase,
			"focusMinutes":         soloTimer.FocusMinutes,
			"breakMinutes":         soloTimer.BreakMinutes,
			"endsAt":               soloTimer.PhaseEndsAt.UTC().Format(time.RFC3339Nano),
			"secondsLeft":          seconds,
			"breakPending":         soloBreakPending(soloTimer),
			"stopwatch":            soloTimer.Stopwatch,
			"startedAt":            soloTimer.PhaseStartedAt.UTC().Format(time.RFC3339Nano),
			"stopwatchPaused":      soloTimer.StopwatchPaused(),
			"stopwatchBaseSeconds": soloTimer.StopwatchBankedSeconds(),
		}
	}

	roomsOut := make([]map[string]any, 0, len(rooms))
	for _, rm := range rooms {
		roomTodoList, _ := a.roomTodos(ctx, rm.ID)
		grouped := groupRoomTodos(roomTodoList, u.ID)
		roomTimer, transitioned, _ := a.normalizeTimer(ctx, rm.ID, u.ID)
		if transitioned {
			a.broadcastTimerPhase(rm, roomTimer)
		}
		roomsOut = append(roomsOut, map[string]any{
			"code":           rm.Code,
			"name":           rm.Name,
			"focusMinutes":   rm.FocusMinutes,
			"breakMinutes":   rm.BreakMinutes,
			"autoSessions":   rm.AutoSessions,
			"requireCheckin": rm.RequireCheckin,
			"timer":          apiRoomTimer(roomTimer),
			"mine":           apiTodos(grouped.Mine),
			"others":         apiTodos(grouped.Others),
		})
	}

	writeJSON(w, map[string]any{
		"soloTimer": solo,
		"todos":     apiTodos(todos),
		"rooms":     roomsOut,
	})
}

// apiAdmin feeds the SPA admin page: the same aggregates loadAdminPage gave
// the template. The page-level requireAdmin gate stays; this re-checks the
// role and answers 403 JSON so a stale SPA can render the forbidden card.
func (a *app) apiAdmin(w http.ResponseWriter, r *http.Request) {
	actor, _ := a.currentUser(r)
	if !canAccessAdmin(actor.Role) {
		writeJSONError(w, http.StatusForbidden, "This space is limited to platform administrators.")
		return
	}
	data, err := a.loadAdminPage(r.Context(), actor.Role == roleOwner)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "could not load admin space")
		return
	}
	users := make([]map[string]any, 0, len(data.Users))
	for _, u := range data.Users {
		row := map[string]any{
			"id": u.ID, "username": u.Username, "role": u.Role,
			"joinedAt": u.JoinedAt.Format("2006-01-02"), "joined": u.JoinedAt.Format("Jan 2, 2006"),
			"roomsCount": u.RoomsCount, "focusMinutes": u.FocusMinutes,
			"focusTime": formatFocusDuration(u.FocusMinutes),
		}
		if u.LastActivityAt != nil {
			row["lastActivity"] = u.LastActivityAt.Format("Jan 2, 2006")
		}
		users = append(users, row)
	}
	rooms := make([]map[string]any, 0, len(data.Rooms))
	for _, rm := range data.Rooms {
		rooms = append(rooms, map[string]any{
			"id": rm.ID, "name": rm.Name, "code": rm.Code, "creator": rm.Creator,
			"membersCount": rm.MembersCount, "active": rm.Active,
			"createdAt": rm.CreatedAt.Format("2006-01-02"), "created": rm.CreatedAt.Format("Jan 2, 2006"),
		})
	}
	writeJSON(w, map[string]any{
		"overview": map[string]int{
			"users": data.Overview.Users, "rooms": data.Overview.Rooms,
			"activeRoomTimers": data.Overview.ActiveRoomTimers, "totalFocusMinutes": data.Overview.TotalFocusMinutes,
		},
		"totalFocusTime": formatFocusDuration(data.Overview.TotalFocusMinutes),
		"users":          users, "rooms": rooms, "isOwner": data.IsOwner,
	})
}

// apiRoom feeds the SPA room page. Non-members get the invite verdict (the
// page-level handler already 404s unknown rooms); members get the full room
// state — the JSON twin of roomPage.
func (a *app) apiRoom(w http.ResponseWriter, r *http.Request) {
	u, _ := a.currentUser(r)
	// The heaviest read in the app -- timer, participants and every todo in
	// the room -- and clients refetch it on every broadcast, so it is the one
	// worth a ceiling. Well above what a member in a busy room produces.
	if !a.limiter.allow("roomread:"+u.ID, maxRoomReadsPerMinute, time.Minute) {
		writeJSONError(w, http.StatusTooManyRequests, "Too many requests — slow down.")
		return
	}
	rm, ok := a.findRoom(r.Context(), r.PathValue("code"))
	if !ok {
		writeJSONError(w, http.StatusNotFound, "room not found")
		return
	}
	if !a.isRoomMember(r.Context(), rm.ID, u.ID) {
		writeJSON(w, map[string]any{"invite": map[string]string{"name": rm.Name, "code": rm.Code}})
		return
	}
	timer, transitioned, _ := a.normalizeTimer(r.Context(), rm.ID, u.ID)
	if transitioned {
		a.broadcastTimerPhase(rm, timer)
	}
	// A temporary room whose run just ended has been deleted by the line above.
	// Answer the poll that triggered it with a 404 so the /f/{code} view heads
	// home immediately instead of flashing an idle state it can't act on.
	// (timer==nil without a transition is the pre-start waiting room, which
	// stays.)
	if rm.Ephemeral && transitioned && timer == nil {
		writeJSONError(w, http.StatusNotFound, "room not found")
		return
	}
	todos, _ := a.roomTodos(r.Context(), rm.ID)
	grouped := groupRoomTodos(todos, u.ID)
	memberCount, _ := a.roomMemberCount(r.Context(), rm.ID)
	waiting := false
	if timer == nil || (timer.Phase == "focus" && !timer.Participant) {
		waiting = a.roomWaiting(r.Context(), rm.ID, u.ID)
	}
	payload := map[string]any{
		"room": map[string]any{
			"code":           rm.Code,
			"name":           rm.Name,
			"focusMinutes":   rm.FocusMinutes,
			"breakMinutes":   rm.BreakMinutes,
			"autoSessions":   rm.AutoSessions,
			"autoRoll":       rm.AutoRoll,
			"ephemeral":      rm.Ephemeral,
			"stopwatch":      rm.Stopwatch,
			"requireCheckin": rm.RequireCheckin,
		},
		"isCreator": rm.CreatorID == u.ID,
		// Room admin, for the controls that need it -- the sound, and the
		// link into the room's history. Room settings deliberately do not:
		// any member can change the timer, so a room can organise itself
		// when nobody with a badge is around.
		"viewerAdmin": a.canAdminRoom(r.Context(), rm, u.ID),
		"memberCount": memberCount,
		"timer":       apiRoomTimer(timer),
		"waiting":     waiting,
		"mine":        apiTodos(grouped.Mine),
		"others":      apiTodos(grouped.Others),
	}
	// Temporary rooms draw their "who's here" heads from the waiting list before
	// a run exists, so the /f/{code} screen isn't empty while people gather.
	if rm.Ephemeral && timer == nil {
		waiters, _ := a.roomWaitingUsers(r.Context(), rm.ID)
		payload["waiters"] = apiUsers(waiters)
	}
	writeJSON(w, payload)
}

// apiRoomMembers mirrors roomMembersPage: each member plus whether the
// viewer may open their profile (self or an existing connection).
func (a *app) apiRoomMembers(w http.ResponseWriter, r *http.Request) {
	u, _ := a.currentUser(r)
	rm, ok := a.findRoom(r.Context(), r.PathValue("code"))
	if !ok {
		writeJSONError(w, http.StatusNotFound, "room not found")
		return
	}
	if !a.isRoomMember(r.Context(), rm.ID, u.ID) {
		writeJSONError(w, http.StatusForbidden, "room membership required")
		return
	}
	roster, _ := a.roomRoster(r.Context(), rm)
	viewerAdmin := a.canAdminRoom(r.Context(), rm, u.ID)
	out := make([]map[string]any, 0, len(roster))
	for _, m := range roster {
		out = append(out, map[string]any{
			"user":      apiUsers([]user{m.User})[0],
			"self":      m.User.ID == u.ID,
			"connected": m.User.ID != u.ID && a.areConnected(r.Context(), u.ID, m.User.ID),
			"admin":     m.IsAdmin(),
			"creator":   m.Creator,
		})
	}
	payload := map[string]any{
		"room":        map[string]string{"code": rm.Code, "name": rm.Name},
		"members":     out,
		"viewerAdmin": viewerAdmin,
		"viewerOwner": rm.CreatorID == u.ID,
		// Temporary rooms can't change hands, so their page shouldn't offer it.
		"canTransfer": rm.CreatorID == u.ID && !rm.Ephemeral,
	}
	// A pending transfer is shown to the owner who started it and to nobody
	// else: the recipient finds out when the room is theirs, so a handover
	// that gets taken back within the window was never visible to them.
	if rm.CreatorID == u.ID && !rm.OwnershipTransferAt.IsZero() {
		payload["pendingTransfer"] = map[string]any{
			"userId":    rm.PendingOwnerID,
			"settlesAt": rm.OwnershipTransferAt.UTC().Format(time.RFC3339),
		}
	}
	// Deliberately no focus stats, activity or last-seen: a room admin manages
	// the room, and never gets a window onto what its members are doing.
	writeJSON(w, payload)
}

// apiConnections lists the caller's connections with their heatmaps, newest
// first — the JSON twin of connectionViews for the SPA connections page.
func (a *app) apiConnections(w http.ResponseWriter, r *http.Request) {
	u, _ := a.currentUser(r)
	views := a.connectionViews(r.Context(), u.ID)
	out := []map[string]any{}
	for _, v := range views {
		out = append(out, map[string]any{
			"user": apiUser{
				ID:            v.ProfileUser.ID,
				Username:      v.ProfileUser.Username,
				DisplayName:   v.ProfileUser.DisplayName,
				HasAvatar:     v.ProfileUser.HasAvatar,
				AvatarVersion: v.ProfileUser.AvatarVersion,
			},
			"heatmap": heatmapJSON(heatmapData{
				Cells:        v.Activity,
				Months:       v.ActivityMonths,
				Weeks:        v.ActivityWeeks,
				TotalMinutes: v.ActivityTotalMinutes,
			}),
		})
	}
	writeJSON(w, map[string]any{"connections": out})
}

// apiPublicProfile mirrors publicProfilePage's decision tree for the SPA:
// the page-level handler already resolved guest/invalid-username cases with
// real 404s/redirects, so this only serves signed-in viewers. A non-connection
// gets the same body as a nonexistent username, preserving the privacy rule.
func (a *app) apiPublicProfile(w http.ResponseWriter, r *http.Request) {
	u, _ := a.currentUser(r)
	username := strings.ToLower(strings.TrimSpace(r.PathValue("username")))
	if !usernamePattern.MatchString(username) {
		writeJSON(w, map[string]any{"notFound": true})
		return
	}
	var target user
	err := a.db.QueryRow(r.Context(), `
		SELECT id, username, display_name, avatar IS NOT NULL,
			COALESCE(EXTRACT(EPOCH FROM avatar_updated_at), 0)::bigint
		FROM users WHERE username = $1`, username).Scan(
		&target.ID, &target.Username, &target.DisplayName, &target.HasAvatar, &target.AvatarVersion)
	if err != nil {
		writeJSON(w, map[string]any{"notFound": true})
		return
	}
	if target.ID == u.ID {
		writeJSON(w, map[string]any{"redirect": "/profile"})
		return
	}
	token := r.URL.Query().Get("connect")
	connected := a.areConnected(r.Context(), u.ID, target.ID)
	if token != "" && !connected && a.peekConnectToken(r.Context(), target.ID, token) {
		writeJSON(w, map[string]any{"confirm": map[string]any{
			"username":    target.Username,
			"displayName": target.DisplayName,
			"token":       token,
		}})
		return
	}
	if !connected {
		writeJSON(w, map[string]any{"notFound": true})
		return
	}
	heat, _ := a.activity(r.Context(), target.ID)
	writeJSON(w, map[string]any{"profile": map[string]any{
		"user": apiUser{
			ID:            target.ID,
			Username:      target.Username,
			DisplayName:   target.DisplayName,
			HasAvatar:     target.HasAvatar,
			AvatarVersion: target.AvatarVersion,
		},
		"heatmap": heatmapJSON(heat),
	}})
}

// apiJoinContext mirrors joinRoomConfirm's decision tree for the SPA join
// page: a `redirect` verdict for the cases the legacy handler solved with
// http.Redirect, or the room to confirm joining.
func (a *app) apiJoinContext(w http.ResponseWriter, r *http.Request) {
	u, _ := a.currentUser(r)
	code := normalizeRoomCode(r.URL.Query().Get("code"))
	if code == "" {
		writeJSON(w, map[string]string{"redirect": "/dashboard?error=" + url.QueryEscape("Enter a room code to join.")})
		return
	}
	// Same enumeration guard (and bucket) as joinRoom: this endpoint answers
	// "does this code exist" just as directly.
	if !a.limiter.allow("joincode:"+u.ID, 20, 10*time.Minute) {
		writeJSON(w, map[string]string{"redirect": "/dashboard?error=" + url.QueryEscape("Too many join attempts. Try again in a few minutes.")})
		return
	}
	rm, ok := a.findRoom(r.Context(), code)
	if !ok {
		writeJSON(w, map[string]string{"redirect": "/dashboard?error=" + url.QueryEscape("No room found with that code.")})
		return
	}
	if a.isRoomMember(r.Context(), rm.ID, u.ID) {
		writeJSON(w, map[string]string{"redirect": "/r/" + rm.Code})
		return
	}
	writeJSON(w, map[string]any{"room": map[string]string{"name": rm.Name, "code": rm.Code}})
}

// apiDiscordLinkContext peeks (never consumes) a Discord link token, exactly
// like discordLinkPage; redemption stays with the legacy POST handler.
func (a *app) apiDiscordLinkContext(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	var discordUsername string
	err := a.db.QueryRow(r.Context(), `
		SELECT discord_username FROM discord_link_tokens
		WHERE token_hash = $1 AND expires_at > now()`, hashToken(token)).Scan(&discordUsername)
	if err != nil {
		writeJSON(w, map[string]string{"redirect": "/profile?error=" + url.QueryEscape("That Discord link is invalid or has expired — run /junkie link again.")})
		return
	}
	writeJSON(w, map[string]string{"discordUsername": discordUsername})
}

// loginTimingHash is a throwaway hash at the same cost as a real stored
// password, compared against when the username doesn't exist so that both
// outcomes take about as long. The plaintext behind it is random per process
// and never accepted anywhere — it exists only to burn the same CPU.
var loginTimingHash, _ = bcrypt.GenerateFromPassword([]byte(randomHex(16)), bcrypt.DefaultCost)

// apiLogin and apiSignup are the JSON twins of login/signup: identical
// validation messages, rate-limit keys, and session behavior, but a JSON
// verdict instead of a rendered template. The legacy form handlers stay
// untouched until cutover.
func (a *app) apiLogin(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	username := strings.ToLower(strings.TrimSpace(r.FormValue("username")))
	password := r.FormValue("password")
	next := safeNext(r.FormValue("next"))
	// The per-user bucket is keyed on validUsername only: no account can exist
	// under a name that fails the pattern, so an unparseable name has nothing
	// to protect — and keying on raw input let one caller mint an unbounded
	// number of distinct buckets from the request body.
	if !a.limiter.allow("login:"+clientIP(r), 20, 5*time.Minute) ||
		(validUsername(username) && !a.limiter.allow("login-user:"+username, 10, 15*time.Minute)) {
		writeJSONError(w, http.StatusTooManyRequests, "Too many sign-in attempts. Try again in a few minutes.")
		return
	}
	var id, hash string
	err := a.db.QueryRow(ctx, `SELECT id, password_hash FROM users WHERE username = $1`, username).Scan(&id, &hash)
	if err != nil {
		// Spend a comparable bcrypt round anyway. Returning early here made
		// "no such user" answer in microseconds while a real account paid the
		// full hash cost, so response time told an attacker which usernames
		// exist without ever guessing a password.
		_ = bcrypt.CompareHashAndPassword(loginTimingHash, []byte(password))
		writeJSONError(w, http.StatusUnauthorized, "Username or password is incorrect.")
		return
	}
	if bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) != nil {
		writeJSONError(w, http.StatusUnauthorized, "Username or password is incorrect.")
		return
	}
	a.createSession(w, r, id)
	// No IP address: this is the log's highest-volume row and its only
	// PII-adjacent one, and the security value is in knowing that a sign-in
	// happened, not in keeping a location history to have to disclose.
	a.logEvent(r.Context(), id, eventSignedIn, "user", id, "", nil)
	writeJSON(w, map[string]string{"next": next})
}

func (a *app) apiSignup(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	username := strings.ToLower(strings.TrimSpace(r.FormValue("username")))
	password := r.FormValue("password")
	next := safeNext(r.FormValue("next"))
	if username == "" || password == "" {
		writeJSONError(w, http.StatusBadRequest, "Username and password are required.")
		return
	}
	if !validUsername(username) {
		writeJSONError(w, http.StatusBadRequest, "Usernames are 2–32 characters: lowercase letters, numbers, dots, dashes, underscores.")
		return
	}
	if len([]rune(password)) < minPasswordLength {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("Passwords must be at least %d characters.", minPasswordLength))
		return
	}
	if len(password) > maxPasswordBytes {
		writeJSONError(w, http.StatusBadRequest, "That password is too long.")
		return
	}
	if strings.EqualFold(password, username) {
		writeJSONError(w, http.StatusBadRequest, "Your password can't be your username.")
		return
	}
	if !a.limiter.allow("signup:"+clientIP(r), 10, time.Hour) {
		writeJSONError(w, http.StatusTooManyRequests, "Too many new accounts from this address. Try again later.")
		return
	}
	displayName := displayNameFromUsername(username)
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "could not hash password")
		return
	}
	var id string
	err = a.db.QueryRow(ctx, `INSERT INTO users (username, display_name, password_hash) VALUES ($1, $2, $3) RETURNING id`, username, displayName, string(hash)).Scan(&id)
	if err == nil {
		a.logEvent(ctx, id, eventAccountCreated, "user", id, "", map[string]string{"username": username})
	}
	if err != nil {
		writeJSONError(w, http.StatusConflict, "That username is already taken.")
		return
	}
	a.createSession(w, r, id)
	writeJSON(w, map[string]string{"next": next})
}
