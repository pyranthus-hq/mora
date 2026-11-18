package mora

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/pyranthus-hq/mora/internal/imessage"
	"github.com/pyranthus-hq/mora/internal/memory"
)

func decodeLines(t *testing.T, out string) []map[string]any {
	t.Helper()
	var docs []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if line == "" {
			continue
		}
		var doc map[string]any
		if err := json.Unmarshal([]byte(line), &doc); err != nil {
			t.Fatalf("line is not one JSON object: %v\n%q", err, line)
		}
		docs = append(docs, doc)
	}
	return docs
}

func TestConnectProgressSinkEmitsPhasesAndThrottles(t *testing.T) {
	var out bytes.Buffer
	clock := time.Date(2026, 9, 10, 0, 0, 0, 0, time.UTC)
	sink := newConnectProgressSink(&out, func() time.Time { return clock })
	sink.Phase("checking_access")
	sink.Phase("reading")
	sink.AddChat(3) // three messages read
	sink.AddWritten()
	sink.AddChat(2) // still inside the 500 ms window: no line
	sink.AddWritten()
	clock = clock.Add(600 * time.Millisecond)
	sink.AddChat(1) // window elapsed: one line
	sink.AddWritten()
	sink.Phase("done")
	docs := decodeLines(t, out.String())
	if len(docs) != 4 {
		t.Fatalf("want 4 lines (2 phases, 1 throttled tick, done), got %d:\n%s", len(docs), out.String())
	}
	for _, d := range docs {
		if d["schema"] != "mora.connect.progress" || d["schema_version"] != float64(1) {
			t.Fatalf("bad envelope: %v", d)
		}
	}
	last := docs[3]
	if last["phase"] != "done" || last["messages_read"] != float64(6) || last["chats"] != float64(3) || last["elapsed_ms"] != float64(600) {
		t.Fatalf("done line wrong: %v", last)
	}
}

func TestMessageCountReadsTheConversationPayload(t *testing.T) {
	if got := imessage.MessageCount(memory.Item{}); got != 0 {
		t.Fatalf("no payload must count 0, got %d", got)
	}
	if got := imessage.MessageCount(imessage.SyntheticConversationItem(4)); got != 4 {
		t.Fatalf("want 4, got %d", got)
	}
}

func TestConnectIMessageProgressRequiresJSON(t *testing.T) {
	withTempHome(t)
	run(t, "init")
	if _, err := runErr(t, "connect", "imessage", "--progress"); err == nil || !strings.Contains(err.Error(), "--progress requires --json") {
		t.Fatalf("want usage error, got %v", err)
	}
}

func TestConnectIMessageProgressStreamsAndEndsWithReceipt(t *testing.T) {
	withTempHome(t)
	run(t, "init")
	restoreFetcher := stubIMessageFetcherPages(t, 2, 3) // two chats, three messages each
	defer restoreFetcher()
	restoreReady := stubIMessageReadiness(t, true)
	defer restoreReady()
	stdout, stderr, err := runSplit(t, "connect", "imessage", "--json", "--progress")
	if err != nil {
		t.Fatalf("connect: %v (stderr %q)", err, stderr)
	}
	docs := decodeLines(t, stdout)
	if len(docs) < 3 {
		t.Fatalf("want progress lines plus receipt, got %d:\n%s", len(docs), stdout)
	}
	if len(docs) == 0 {
		t.Fatal("missing receipt")
	}
	receipt := docs[len(docs)-1]
	if receipt["schema"] != "mora.connect.imessage" || receipt["connected"] != true || receipt["ready"] != true {
		t.Fatalf("last line must be the receipt: %v", receipt)
	}
	if receipt["chats"] != float64(2) || receipt["messages_read"] != float64(6) || receipt["cancelled"] != false {
		t.Fatalf("receipt counts wrong: %v", receipt)
	}
	for _, d := range docs[:len(docs)-1] {
		if d["schema"] != "mora.connect.progress" {
			t.Fatalf("non-progress line before the receipt: %v", d)
		}
	}
	if !strings.Contains(stderr, "enabled imessage") {
		t.Fatal("the readiness prose must go to stderr under --json")
	}
}

func TestConnectIMessageJSONWithoutProgressStillCounts(t *testing.T) {
	withTempHome(t)
	run(t, "init")
	restoreFetcher := stubIMessageFetcherPages(t, 2, 3)
	defer restoreFetcher()
	restoreReady := stubIMessageReadiness(t, true)
	defer restoreReady()
	stdout, _, err := runSplit(t, "connect", "imessage", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var receipt map[string]any
	if err := json.Unmarshal([]byte(stdout), &receipt); err != nil {
		t.Fatalf("%v\n%s", err, stdout)
	}
	if receipt["chats"] != float64(2) || receipt["messages_read"] != float64(6) {
		t.Fatalf("counts must not depend on --progress: %v", receipt)
	}
}

func TestConnectIMessageCancelMidRunKeepsPagesAndResumes(t *testing.T) {
	withTempHome(t)
	run(t, "init")
	cfg, err := loadConfigFor(testCtx(t))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(testCtx(t))
	// The fetcher cancels the run after it has served page 1, so page 1 is
	// written and checkpointed while page 2 is never fetched.
	restoreFetcher := stubIMessageFetcherCancelAfter(t, 3, 2, 1, cancel)
	defer func() { restoreFetcher() }()
	restoreReady := stubIMessageReadiness(t, true)
	defer restoreReady()
	var stdout, stderr bytes.Buffer
	if err := Run(ctx, []string{"connect", "imessage", "--json", "--progress"}, &stdout, &stderr, strings.NewReader("")); err != nil {
		t.Fatalf("cancelled connect must exit 0, got %v", err)
	}
	docs := decodeLines(t, stdout.String())
	if len(docs) == 0 {
		t.Fatal("missing receipt")
	}
	receipt := docs[len(docs)-1]
	if receipt["cancelled"] != true || receipt["chats"] != float64(1) {
		t.Fatalf("receipt after cancel: %v", receipt)
	}
	written, _ := filepath.Glob(filepath.Join(sourcesRoot(cfg), "imessage", "*.md"))
	if len(written) != 1 {
		t.Fatalf("page 1 must be on disk after cancel, found %d files", len(written))
	}
	st, err := memory.LoadStatus(imessageStatusPath(cfg, "imessage"))
	if err != nil || st == nil || st.Checkpoint == "" {
		t.Fatalf("checkpoint must survive cancel: %+v %v", st, err)
	}
	if st.ErrorCount != 0 || st.LastError != "" || st.ErrorCode != "" {
		t.Fatalf("cancel must not persist failure: %+v", st)
	}
	restoreFetcher()
	restoreFetcher = stubIMessageFetcherPages(t, 3, 2)
	stdout.Reset()
	if err := Run(testCtx(t), []string{"connect", "imessage", "--json"}, &stdout, &stderr, strings.NewReader("")); err != nil {
		t.Fatal(err)
	}
	var second map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &second); err != nil {
		t.Fatal(err)
	}
	if second["cancelled"] != false || second["chats"] != float64(2) {
		t.Fatalf("resume must read only the remaining pages: %v", second)
	}
}

func TestConnectIMessageNotReadyReceiptSaysSo(t *testing.T) {
	withTempHome(t)
	run(t, "init")
	restoreReady := stubIMessageReadiness(t, false)
	defer restoreReady()
	stdout, _, err := runSplit(t, "connect", "imessage", "--json")
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	var receipt map[string]any
	if err := json.Unmarshal([]byte(stdout), &receipt); err != nil {
		t.Fatalf("receipt: %v\n%s", err, stdout)
	}
	if receipt["connected"] != true || receipt["ready"] != false || receipt["chats"] != float64(0) {
		t.Fatalf("not-ready receipt wrong: %v", receipt)
	}
}

func TestConnectIMessageCancelledContextEndsCleanly(t *testing.T) {
	withTempHome(t)
	run(t, "init")
	restoreFetcher := stubIMessageFetcherPages(t, 5, 1)
	defer restoreFetcher()
	restoreReady := stubIMessageReadiness(t, true)
	defer restoreReady()
	ctx, cancel := context.WithCancel(testCtx(t))
	cancel()
	var stdout, stderr bytes.Buffer
	if err := Run(ctx, []string{"connect", "imessage", "--json", "--progress"}, &stdout, &stderr, strings.NewReader("")); err != nil {
		t.Fatalf("cancelled connect must exit 0, got %v", err)
	}
	docs := decodeLines(t, stdout.String())
	if len(docs) == 0 {
		t.Fatal("missing receipt")
	}
	receipt := docs[len(docs)-1]
	if receipt["cancelled"] != true || receipt["chats"] != float64(0) {
		t.Fatalf("receipt must say cancelled: %v", receipt)
	}
}

// stubIMessageFetcherPages replaces newIMessageFetcher with a fetcher that
// yields `chats` synthetic conversations of `messagesEach` messages, one per page.
func stubIMessageFetcherPages(t *testing.T, chats, messagesEach int) func() {
	t.Helper()
	orig := newIMessageFetcher
	newIMessageFetcher = func(string, imessage.DenyList) (iMessageFetcher, error) {
		return imessage.NewSyntheticFetcher(chats, messagesEach), nil
	}
	return func() { newIMessageFetcher = orig }
}

// stubIMessageFetcherCancelAfter is stubIMessageFetcherPages whose fetcher
// calls cancel once `afterPage` pages have been served.
func stubIMessageFetcherCancelAfter(t *testing.T, chats, messagesEach, afterPage int, cancel context.CancelFunc) func() {
	t.Helper()
	orig := newIMessageFetcher
	newIMessageFetcher = func(string, imessage.DenyList) (iMessageFetcher, error) {
		f := imessage.NewSyntheticFetcher(chats, messagesEach)
		f.AfterPage(afterPage, cancel)
		return f, nil
	}
	return func() { newIMessageFetcher = orig }
}

// stubIMessageReadiness replaces the readiness printer so the test never
// touches the host Messages database.
func stubIMessageReadiness(t *testing.T, ready bool) func() {
	t.Helper()
	origGOOS := runtimeGOOS
	runtimeGOOS = func() string { return "darwin" }
	orig := imessageReadinessFn
	imessageReadinessFn = func(Config, io.Writer, bool) bool { return ready }
	return func() { imessageReadinessFn = orig; runtimeGOOS = origGOOS }
}

// A contextual wrapper lets tests inject failures and observe signal delivery.
type connectTestFetcher struct {
	*imessage.SyntheticFetcher
	fetch func(context.Context, memory.ItemKind, memory.FetchWindow, string) (memory.Page, error)
}

func (f connectTestFetcher) FetchPageContext(ctx context.Context, k memory.ItemKind, w memory.FetchWindow, c string) (memory.Page, error) {
	return f.fetch(ctx, k, w, c)
}

func TestConnectIMessageProgressErrorEndsWithReceipt(t *testing.T) {
	withTempHome(t)
	run(t, "init")
	defer stubIMessageReadiness(t, true)()
	orig := newIMessageFetcher
	defer func() { newIMessageFetcher = orig }()
	failure := errors.New("page 1 failed")
	newIMessageFetcher = func(string, imessage.DenyList) (iMessageFetcher, error) {
		return connectTestFetcher{imessage.NewSyntheticFetcher(2, 1), func(context.Context, memory.ItemKind, memory.FetchWindow, string) (memory.Page, error) {
			return memory.Page{}, failure
		}}, nil
	}
	stdout, stderr, err := runSplit(t, "connect", "imessage", "--json", "--progress")
	if err == nil || !strings.Contains(stderr, failure.Error()) {
		t.Fatalf("want nonzero page failure, got %v", err)
	}
	docs := decodeLines(t, stdout)
	if len(docs) < 2 {
		t.Fatalf("missing progress and receipt: %s", stdout)
	}
	last := docs[len(docs)-1]
	if last["schema"] != "mora.connect.imessage" || last["connected"] != true || last["cancelled"] != false {
		t.Fatalf("last line must be error receipt: %v", last)
	}
}

func TestConnectProgressRejectsOtherSources(t *testing.T) {
	withTempHome(t)
	for _, source := range []string{"github", "google", "filesystem", "unknown"} {
		t.Run(source, func(t *testing.T) {
			withTempHome(t)
			var out, stderr bytes.Buffer
			err := cmdConnect(testCtx(t), []string{source, "--json", "--progress"}, &out, &stderr)
			var coded moraError
			if !errors.As(err, &coded) || coded.Code != errCodeUsageUnknownValue || !strings.Contains(err.Error(), "--progress is only supported for imessage") {
				t.Fatalf("want progress usage error, got %v", err)
			}
		})
	}
}

func TestConnectIMessageSIGTERMCancels(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX signals only")
	}
	withTempHome(t)
	run(t, "init")
	defer stubIMessageReadiness(t, true)()
	orig := newIMessageFetcher
	defer func() { newIMessageFetcher = orig }()
	newIMessageFetcher = func(string, imessage.DenyList) (iMessageFetcher, error) {
		f := imessage.NewSyntheticFetcher(3, 1)
		return connectTestFetcher{f, func(ctx context.Context, k memory.ItemKind, w memory.FetchWindow, c string) (memory.Page, error) {
			f.AfterPage(1, func() {
				process, err := os.FindProcess(os.Getpid())
				if err != nil {
					t.Errorf("FindProcess: %v", err)
					return
				}
				if err := process.Signal(syscall.SIGTERM); err != nil {
					t.Errorf("SIGTERM: %v", err)
					return
				}
				select {
				case <-ctx.Done():
				case <-time.After(5 * time.Second):
					t.Error("SIGTERM did not cancel fetch context")
				}
			})
			return f.FetchPageContext(ctx, k, w, c)
		}}, nil
	}
	var out, stderr bytes.Buffer
	err := Run(testCtx(t), []string{"connect", "imessage", "--json", "--progress"}, &out, &stderr, strings.NewReader(""))
	if err != nil {
		t.Fatalf("signal cancellation must exit nil: %v", err)
	}
	docs := decodeLines(t, out.String())
	if len(docs) == 0 {
		t.Fatal("missing receipt")
	}
	last := docs[len(docs)-1]
	if last["schema"] != "mora.connect.imessage" || last["cancelled"] != true || last["chats"] != float64(1) {
		t.Fatalf("signal receipt: %v", last)
	}
}

type connectBlockingWriter struct{ entered, release chan struct{} }

func (w connectBlockingWriter) Write(p []byte) (int, error) {
	close(w.entered)
	<-w.release
	return len(p), nil
}
func TestConnectProgressCountsWhileWriteBlocked(t *testing.T) {
	w := connectBlockingWriter{make(chan struct{}), make(chan struct{})}
	sink := newConnectProgressSink(w, time.Now)
	done := make(chan struct{})
	go func() { sink.Phase("reading"); close(done) }()
	<-w.entered
	counted := make(chan struct{})
	go func() { sink.AddWritten(); sink.Counts(); close(counted) }()
	select {
	case <-counted:
	case <-time.After(time.Second):
		t.Error("stdout write holds count mutex")
	}
	close(w.release)
	<-done
	<-counted
}

func TestConnectIMessagePreservesSourceDeadline(t *testing.T) {
	withTempHome(t)
	run(t, "init")
	defer stubIMessageReadiness(t, true)()
	cfg, err := loadConfigFor(testCtx(t))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(testCtx(t), 30*time.Millisecond)
	defer cancel()
	orig := newIMessageFetcher
	defer func() { newIMessageFetcher = orig }()
	newIMessageFetcher = func(string, imessage.DenyList) (iMessageFetcher, error) {
		f := imessage.NewSyntheticFetcher(1, 1)
		f.AfterPage(1, func() { <-ctx.Done() })
		return f, nil
	}
	sink := newConnectProgressSink(nil, time.Now)
	_, err = ingestIMessageDetailed(withConnectProgress(ctx, sink), cfg, Source{Name: "imessage", Type: "imessage"}, io.Discard)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want source deadline error, got %v", err)
	}
	_, chats, _ := sink.Counts()
	if chats != 0 {
		t.Fatalf("expired deadline must prevent page writes, got %d", chats)
	}
}

// lateTimerContext expires when the test says so. Its Deadline stays far away, so
// a copy of the deadline has not fired when the original has. Real timers allow
// that order only sometimes.
type lateTimerContext struct {
	context.Context
	done chan struct{}
}

func (c lateTimerContext) Deadline() (time.Time, bool) { return time.Now().Add(time.Hour), true }
func (c lateTimerContext) Done() <-chan struct{}       { return c.done }
func (c lateTimerContext) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

func TestConnectIMessageSourceDeadlineBeforeCopiedTimer(t *testing.T) {
	withTempHome(t)
	run(t, "init")
	defer stubIMessageReadiness(t, true)()
	cfg, err := loadConfigFor(testCtx(t))
	if err != nil {
		t.Fatal(err)
	}
	ctx := lateTimerContext{Context: testCtx(t), done: make(chan struct{})}
	orig := newIMessageFetcher
	defer func() { newIMessageFetcher = orig }()
	newIMessageFetcher = func(string, imessage.DenyList) (iMessageFetcher, error) {
		f := imessage.NewSyntheticFetcher(1, 1)
		f.AfterPage(1, func() { close(ctx.done) })
		return f, nil
	}
	sink := newConnectProgressSink(nil, time.Now)
	_, err = ingestIMessageDetailed(withConnectProgress(ctx, sink), cfg, Source{Name: "imessage", Type: "imessage"}, io.Discard)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want source deadline error, got %v", err)
	}
	_, chats, _ := sink.Counts()
	if chats != 0 {
		t.Fatalf("expired deadline must prevent page writes, got %d", chats)
	}
}

func TestConnectIMessageStopDuringFetchSavedStatus(t *testing.T) {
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
			ctx, stop := tc.source(testCtx(t))
			orig := newIMessageFetcher
			defer func() { newIMessageFetcher = orig }()
			newIMessageFetcher = func(string, imessage.DenyList) (iMessageFetcher, error) {
				f := imessage.NewSyntheticFetcher(1, 1)
				// The read is still running when the source stops.
				return connectTestFetcher{f, func(fetchCtx context.Context, _ memory.ItemKind, _ memory.FetchWindow, _ string) (memory.Page, error) {
					stop()
					<-fetchCtx.Done()
					return memory.Page{}, fetchCtx.Err()
				}}, nil
			}
			sink := newConnectProgressSink(nil, time.Now)
			_, err = ingestIMessageDetailed(withConnectProgress(ctx, sink), cfg, Source{Name: "imessage", Type: "imessage"}, io.Discard)
			if !errors.Is(err, tc.want) {
				t.Errorf("want %v, got %v", tc.want, err)
			}
			st, err := loadSyncStatus(imessageStatusPath(cfg, "imessage"))
			if err != nil {
				t.Fatal(err)
			}
			wantText, wantCode := "", ""
			if tc.errors > 0 {
				wantText, wantCode = tc.want.Error()+" (read stopped: context canceled)", connectorErrorCode(tc.want)
			}
			if st.ErrorCount != tc.errors || st.LastError != wantText || string(st.ErrorCode) != wantCode {
				t.Errorf("saved status: count=%d error=%q code=%q, want %d %q %q", st.ErrorCount, st.LastError, st.ErrorCode, tc.errors, wantText, wantCode)
			}
		})
	}
}

// The copy of the deadline can also fire first, while the source context does
// not report it yet. The read is then a deadline too, and is not retried.
func TestConnectPageFetcherCopiedDeadlineFiresFirst(t *testing.T) {
	ingest, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	fetcher := connectPageFetcher{ctx: context.Background(), iMessageFetcher: connectTestFetcher{
		imessage.NewSyntheticFetcher(1, 1),
		func(context.Context, memory.ItemKind, memory.FetchWindow, string) (memory.Page, error) {
			return memory.Page{}, errors.New("interrupted")
		},
	}}
	_, err := fetcher.FetchPageContext(ingest, imessage.KindIMessageChat, memory.FetchWindow{}, "")
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "interrupted") {
		t.Fatalf("want a deadline that names the read error, got %v", err)
	}
	var retry interface{ Retryable() bool }
	if !errors.As(err, &retry) || retry.Retryable() {
		t.Fatalf("a source deadline must not be retried: %v", err)
	}
}

func TestConnectProgressTickerWhileIdleAndStopsBeforeReceipt(t *testing.T) {
	var out bytes.Buffer
	sink := newConnectProgressSink(&out, time.Now)
	stop := sink.StartTicker(context.Background())
	defer stop()
	time.Sleep(3*connectProgressEvery + 100*time.Millisecond)
	stop()
	docs := decodeLines(t, out.String())
	if len(docs) < 2 {
		t.Fatalf("idle sink emitted %d lines, want at least two", len(docs))
	}
	var previous float64 = -1
	for _, doc := range docs {
		elapsed := doc["elapsed_ms"].(float64)
		if doc["schema"] != schemaConnectProgress || doc["messages_read"] != float64(0) || elapsed <= previous {
			t.Fatalf("invalid idle progress: %v", doc)
		}
		previous = elapsed
	}
	if err := json.NewEncoder(&out).Encode(map[string]any{"schema": "mora.connect.imessage", "schema_version": 1, "source": "imessage"}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * connectProgressEvery)
	// Serialize inspection as well, so a broken stop reports trailing output without a data race.
	sink.writeMu.Lock()
	defer sink.writeMu.Unlock()
	docs = decodeLines(t, out.String())
	if docs[len(docs)-1]["schema"] != "mora.connect.imessage" {
		t.Fatal("progress followed the receipt")
	}
}

func TestConnectProgressTickerWiredDuringIdleConnect(t *testing.T) {
	withTempHome(t)
	run(t, "init")
	restore := stubIMessageReadiness(t, false)
	defer restore()
	imessageReadinessFn = func(Config, io.Writer, bool) bool {
		time.Sleep(3*connectProgressEvery + 100*time.Millisecond)
		return false
	}
	stdout, _, err := runSplit(t, "connect", "imessage", "--json", "--progress")
	if err != nil {
		t.Fatal(err)
	}
	docs := decodeLines(t, stdout)
	idleLines := 0
	for _, doc := range docs {
		if doc["schema"] == schemaConnectProgress && doc["phase"] == "checking_access" {
			idleLines++
		}
	}
	if idleLines < 3 {
		t.Fatalf("want initial phase plus two idle ticks, got %d: %s", idleLines, stdout)
	}
	if docs[len(docs)-1]["schema"] != "mora.connect.imessage" {
		t.Fatal("receipt must be last")
	}
}

func TestConnectIMessageChatSelection(t *testing.T) {
	withTempHome(t)
	run(t, "init")
	defer stubIMessageReadiness(t, true)()

	cfg, err := loadConfigFor(testCtx(t))
	if err != nil {
		t.Fatal(err)
	}
	statusPath := imessageStatusPath(cfg, "imessage")
	if err := memory.SaveStatus(statusPath, &memory.SyncStatus{Checkpoint: "42"}); err != nil {
		t.Fatal(err)
	}
	legacy := imessage.MapConversationFn(nil)(imessage.SyntheticConversationItem(1), "personal", connectorBodyBudget)
	if err := writeMappedMemory(cfg, legacy); err != nil {
		t.Fatal(err)
	}

	var selected, cursor string
	orig := newIMessageFetcher
	t.Cleanup(func() { newIMessageFetcher = orig })
	newIMessageFetcher = func(_ string, filter imessage.DenyList) (iMessageFetcher, error) {
		selected = strings.Join(filter.OnlyChatGUIDs, ",")
		if selected == "missing" {
			return nil, imessage.ErrSelectedChatMissing
		}
		return connectTestFetcher{imessage.NewSyntheticFetcher(0, 1), func(_ context.Context, _ memory.ItemKind, _ memory.FetchWindow, token string) (memory.Page, error) {
			cursor = token
			return memory.Page{}, nil
		}}, nil
	}

	run(t, "connect", "imessage", "--chat-guid", "imessage_chat/first", "--chat-guid", "second")
	if selected != "first,second" || cursor != "" {
		t.Fatalf("selection = %q, checkpoint = %q", selected, cursor)
	}
	run(t, "read", legacy.StableID)
	if _, err := connectIMessage(testCtx(t), []string{"--chat-guid", "missing"}, io.Discard, nil, false); !errors.Is(err, imessage.ErrSelectedChatMissing) {
		t.Fatalf("invalid selection: %v", err)
	}
	if _, err := ingestIMessageDetailed(testCtx(t), cfg, Source{ChatGUIDs: []string{"missing"}}, io.Discard); !errors.Is(err, imessage.ErrSelectedChatMissing) {
		t.Fatalf("invalid saved selection: %v", err)
	}
	run(t, "connect", "imessage")
	if selected != "first,second" {
		t.Fatalf("plain connect changed selection to %q", selected)
	}
	if _, err := connectIMessage(testCtx(t), []string{"--all-chats", "--chat-guid", "third"}, io.Discard, nil, false); err == nil {
		t.Fatal("conflicting chat flags succeeded")
	}
	status, err := memory.LoadStatus(statusPath)
	if err != nil {
		t.Fatal(err)
	}
	status.Checkpoint = "99"
	if err := memory.SaveStatus(statusPath, status); err != nil {
		t.Fatal(err)
	}
	run(t, "connect", "imessage", "--all-chats")
	if selected != "" || cursor != "" {
		t.Fatalf("cleared selection = %q, checkpoint = %q", selected, cursor)
	}
}
