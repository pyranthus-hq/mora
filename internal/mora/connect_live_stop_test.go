package mora

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pyranthus-hq/mora/internal/imessage"
	"modernc.org/sqlite"
)

// liveQueryStop is called from inside the chat query of endlessChatDB.
var (
	liveQueryStop     func()
	liveQueryRegister sync.Once
)

// endlessChatDB writes an invented Messages database whose chat query calls
// liveQueryStop and then runs until something interrupts it.
func endlessChatDB(t *testing.T) string {
	t.Helper()
	liveQueryRegister.Do(func() {
		sqlite.MustRegisterScalarFunction("mora_test_stop", 0, func(*sqlite.FunctionContext, []driver.Value) (driver.Value, error) {
			liveQueryStop()
			return int64(0), nil
		})
	})
	path := filepath.Join(t.TempDir(), "invented-chat.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, stmt := range []string{
		`CREATE TABLE message (ROWID INTEGER PRIMARY KEY, guid TEXT, date INTEGER, text TEXT, is_from_me INTEGER, handle_id INTEGER, associated_message_type INTEGER, attributedBody BLOB)`,
		// The bound only keeps a broken interrupt from hanging the test.
		`CREATE VIEW chat AS
		   WITH RECURSIVE n(i) AS (SELECT mora_test_stop() UNION ALL SELECT i+1 FROM n WHERE i < 100000000)
		   SELECT i AS ROWID, 'g' AS guid, 'd' AS display_name, 'c' AS chat_identifier FROM n WHERE i < 0`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

func TestConnectIMessageStopDuringLiveQuerySavedStatus(t *testing.T) {
	for _, tc := range []struct {
		name string
		// source returns the source context and the call that stops it.
		source func(context.Context) (context.Context, func())
		want   error
		errors int
	}{
		{"source deadline before copied timer", func(parent context.Context) (context.Context, func()) {
			ctx := lateTimerContext{Context: parent, done: make(chan struct{})}
			return ctx, func() { close(ctx.done) }
		}, context.DeadlineExceeded, 1},
		{"user cancel", func(parent context.Context) (context.Context, func()) {
			return context.WithCancel(parent)
		}, context.Canceled, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withTempHome(t)
			run(t, "init")
			defer stubIMessageReadiness(t, true)()
			cfg, err := loadConfigFor(testCtx(t))
			if err != nil {
				t.Fatal(err)
			}
			path := endlessChatDB(t)
			ctx, stop := tc.source(testCtx(t))
			liveQueryStop = stop
			orig := newIMessageFetcher
			defer func() { newIMessageFetcher = orig }()
			newIMessageFetcher = func(_ string, deny imessage.DenyList) (iMessageFetcher, error) {
				return imessage.NewLiveFetcher(path, deny)
			}
			sink := newConnectProgressSink(nil, time.Now)
			res, err := ingestIMessageDetailed(withConnectProgress(ctx, sink), cfg, Source{Name: "imessage", Type: "imessage"}, io.Discard)
			if !errors.Is(err, tc.want) {
				t.Errorf("want %v, got %v", tc.want, err)
			}
			if res.Stages.Retries != 0 {
				t.Errorf("a stopped source was retried %d times", res.Stages.Retries)
			}
			st, err := loadSyncStatus(imessageStatusPath(cfg, "imessage"))
			if err != nil {
				t.Fatal(err)
			}
			if st.ErrorCount != tc.errors {
				t.Errorf("saved status: count=%d error=%q code=%q, want count %d", st.ErrorCount, st.LastError, st.ErrorCode, tc.errors)
			}
			if tc.errors == 0 {
				if st.LastError != "" || st.ErrorCode != "" {
					t.Errorf("saved status of a cancel: error=%q code=%q", st.LastError, st.ErrorCode)
				}
				return
			}
			// The status names the deadline and still says which step it stopped.
			if !strings.HasPrefix(st.LastError, tc.want.Error()) || !strings.Contains(st.LastError, "chats: ") || string(st.ErrorCode) != connectorErrorCode(tc.want) {
				t.Errorf("saved status: error=%q code=%q", st.LastError, st.ErrorCode)
			}
		})
	}
}
