package web

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/zweiundeins/lith/edge"
	lithlive "github.com/zweiundeins/lith/live"
	"github.com/zweiundeins/lith/sqlite"
	"github.com/zweiundeins/lith/sse"

	"kanban/internal/app"
	"kanban/internal/live"
	"kanban/internal/views"
)

// stream is the page's live view: the whole board after every change, who
// is on it, its card's dialog, and its own messages. The page sends the
// card it shows, the last message it has, and the build and assets that
// rendered it in Datastar's signals. On a deploy the stream ends with
// Stopping's notice and sse.Reconnect, so the page opens it again; a page
// whose scripts or stylesheet changed is asked to reload (refresh). The
// stream counts under the client's address (live.Options.MaxStreamsPerClient),
// not under the account: the demo's accounts are shared by everyone. Its
// statuses carry no text: the page says what went wrong in its own words.
func (s *Server) stream(w http.ResponseWriter, r *http.Request) {
	u := userOf(r)
	if u == nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	board := pathID(r, "b")
	tab := r.URL.Query().Get("tab")
	var page views.StreamState
	// The stream keeps what it read while it is open: a page sends under 200 bytes.
	if !tabRe.MatchString(tab) || sse.ReadSignalsLimit(w, r, &page, 8<<10) != nil {
		w.WriteHeader(http.StatusBadRequest) // no page of ours sends it
		return
	}
	if ok, err := s.App.IsMember(r.Context(), board, u.ID); err != nil {
		s.Log.Error("stream", "board", board, "err", err)
		w.WriteHeader(http.StatusInternalServerError)
		return
	} else if !ok {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	tab = tabOf(r, tab)
	seat := s.Seats.Join(u.ID, board, tab, max(page.Card, 0))
	defer s.Seats.Leave(seat)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	tag, _ := r.Context().Value(sessionTagKey).(string)
	defer s.streams.add(tag, sessionStream{id: app.TabTopic(u.ID, tab), cancel: cancel})()
	r = r.WithContext(ctx)
	err := s.Hub.Serve(w, r, lithlive.Spec{
		ID:        app.TabTopic(u.ID, tab),
		Client:    edge.ClientKey(r),
		Views:     []lithlive.View{s.tabView(u.ID, tab, page.Outbox), s.boardView(board), s.presenceView(board)},
		WriteTick: live.NewStream(u.ID, seat, page.Outbox).WriteTick,
		Reconnect: views.StreamID,
		Build:     page.Build,
		Refresh: func(context.Context, lithlive.RefreshRequest) ([][]byte, error) {
			return s.refresh(page.Assets), nil
		},
	})
	if err != nil && r.Context().Err() == nil {
		s.Log.Debug("stream ended", "board", board, "err", err)
	}
}

// update asks the page to reload (views.UpdateSignal).
var update = sse.PatchSignals([]byte(`{"`+views.UpdateSignal+`":true}`), false)

// refresh is the stream's live.Spec.Refresh, for a page that a former build
// rendered. The stream's views send everything that changes on the page
// afresh: the board, the open card's dialog, who is there and the tab's
// messages. Only the shell around them stays as that build drew it, so a
// page with the same scripts and stylesheet is current (nil), and one whose
// assets changed is asked to reload: new markup would meet old code.
func (s *Server) refresh(assets string) [][]byte {
	if assets == s.assets {
		return nil
	}
	return [][]byte{update}
}

// Stopping is the hub's live.Options.Stopping: a stream that a deploy ends
// tells its page why, in the offline banner, which the new process's first
// board frame clears.
func Stopping(lithlive.Spec) [][]byte { return [][]byte{stopping} }

var stopping = func() []byte {
	js, err := json.Marshal(map[string]string{"_offline": views.Updating})
	if err != nil {
		panic(err)
	}
	return sse.PatchSignals(js, false)
}()

// reads is what a view's Render queries: the statements its worker
// prepared once, in the render's transaction.
func reads(ctx context.Context, tx *sql.Tx) sqlite.Querier {
	if q, ok := sqlite.QuerierFrom(ctx); ok {
		return q
	}
	return tx
}

// boardView is the board's frame, the same for everyone on it.
func (s *Server) boardView(board int64) lithlive.View {
	key := app.BoardTopic(board)
	var prev *live.Board
	return lithlive.View{Key: key, Topics: []string{key}, Render: func(ctx context.Context, tx *sql.Tx) (any, error) {
		f, err := s.Render.Board(ctx, reads(ctx, tx), board, s.Seats.OpenCards(board))
		if err != nil {
			return nil, err
		}
		if !f.Prepare(prev) {
			return nil, nil
		}
		prev = f
		return f, nil
	}}
}

// presenceView is who is on the board. It renders again whenever a stream
// comes or goes, and when a user's grace period ends.
func (s *Server) presenceView(board int64) lithlive.View {
	key := live.PresenceTopic(board)
	var prev *live.Presence
	return lithlive.View{Key: key, Topics: []string{key}, Presence: true, Render: func(ctx context.Context, tx *sql.Tx) (any, error) {
		members, err := app.ReadMembers(ctx, reads(ctx, tx), board)
		if err != nil {
			return nil, err
		}
		present := s.Seats.Present(board)
		var users []int64
		for _, m := range members {
			if slices.Contains(present, m.ID) {
				users = append(users, m.ID)
			}
		}
		if prev != nil && slices.Equal(prev.Users, users) {
			return nil, nil
		}
		prev = &live.Presence{Users: users, Event: sse.PatchElements(s.Render.Presence(members, present))}
		return prev, nil
	}}
}

// keepMessages is how many of a tab's newest messages its frame carries:
// a stream that fell further behind loses the oldest outcomes, not the
// board.
const keepMessages = 32

// outboxQuery reads a tab's newest messages after an id. tab_outbox has
// no index on the tab: it walks every message after that id.
const outboxQuery = `SELECT id, board_id, after, signals, status, toasts FROM tab_outbox
	WHERE id > ? AND tab = ? AND user_id = ? ORDER BY id DESC LIMIT ?`

// tabView is the newest messages of the tab's outbox, each formatted once.
// A render reads only the messages after the newest it has read, or after
// from, the last one the page has.
func (s *Server) tabView(user int64, tab string, from int64) lithlive.View {
	key := app.TabTopic(user, tab)
	var msgs []live.Message
	last := from
	return lithlive.View{Key: key, Topics: []string{key}, Render: func(ctx context.Context, tx *sql.Tx) (any, error) {
		rows, err := reads(ctx, tx).QueryContext(ctx, outboxQuery, last, tab, user, keepMessages)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var fresh []live.Message
		for rows.Next() {
			var id, board, after int64
			var signals string
			var status, toasts sql.NullString
			if err := rows.Scan(&id, &board, &after, &signals, &status, &toasts); err != nil {
				return nil, err
			}
			fresh = append(fresh, message(id, board, after, signals, status, toasts))
		}
		if err := rows.Err(); err != nil || len(fresh) == 0 {
			return nil, err
		}
		slices.Reverse(fresh)
		next := make([]live.Message, 0, keepMessages)
		next = append(next, msgs[max(0, len(msgs)+len(fresh)-keepMessages):]...)
		msgs, last = append(next, fresh...), fresh[len(fresh)-1].ID
		return &live.Tab{Messages: msgs}, nil
	}}
}

func message(id, board, after int64, signals string, status, toasts sql.NullString) live.Message {
	m := live.Message{ID: id, After: after}
	var html []byte
	if status.Valid {
		html = append(html, render(views.Status(status.String))...)
	}
	if toasts.Valid {
		html = append(html, render(views.Toasts(board, toasts.String))...)
	}
	if html != nil {
		m.Events = append(m.Events, sse.PatchElements(html))
	}
	m.Events = append(m.Events, sse.PatchSignals(withOutbox(signals, id), false))
	return m
}

// withOutbox adds the message's id to its signals: the page sends it back
// as the last message it has when its stream reconnects.
func withOutbox(signals string, id int64) []byte {
	b := strconv.AppendInt([]byte(`{"outbox":`), id, 10)
	rest := strings.TrimPrefix(strings.TrimSpace(signals), "{")
	if strings.TrimSpace(rest) != "}" {
		b = append(b, ',')
	}
	return append(b, rest...)
}
