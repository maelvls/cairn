package server

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestCommentsStream_Live checks the SSE endpoint end to end: a signed-in
// client opens the stream, another request posts a comment on the same
// artifact, and the first stream delivers it. The stream is cut from the
// client side (ctx cancellation) once the event is observed.
func TestCommentsStream_Live(t *testing.T) {
	_, ts := testServer(t)
	admin := login(t, ts.URL, "admin@example.com", "admin-password")
	aid := createArtifact(t, admin, "demo", false)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, "GET", ts.URL+"/api/artifacts/"+aid+"/comments/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+admin.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("stream: HTTP %d", resp.StatusCode)
	}

	// Post a comment on the same artifact. Give the server a moment to open
	// its subscription before the publish happens.
	time.Sleep(50 * time.Millisecond)
	admin.mustDo("POST", "/api/artifacts/"+aid+"/comments", map[string]any{"body": "hello"}, nil, http.StatusCreated)

	// Read one SSE frame.
	frame := readOneFrame(t, resp.Body, 3*time.Second)
	if !strings.Contains(frame, "event: comment.created") {
		t.Fatalf("stream missing comment.created event:\n%s", frame)
	}
	if !strings.Contains(frame, "\"body\":\"hello\"") {
		t.Fatalf("stream missing the comment body:\n%s", frame)
	}
}

// readOneFrame reads SSE frames until it finds one that has a data: line
// (skipping heartbeat ": ping" and the initial ": watching ..." comments),
// or fails the test after timeout.
func readOneFrame(t *testing.T, body io.Reader, timeout time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(timeout)
	br := bufio.NewReader(body)
	var frame strings.Builder
	for time.Now().Before(deadline) {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("stream read: %v", err)
		}
		frame.WriteString(line)
		if line == "\n" || line == "\r\n" {
			s := frame.String()
			if strings.Contains(s, "data:") && !strings.Contains(s, "event: ready") {
				return s
			}
			frame.Reset()
		}
	}
	t.Fatalf("no data frame within %s. last partial frame:\n%s", timeout, frame.String())
	return ""
}

// TestSSE_FrameFormat sanity-checks the event frame layout the server
// writes: id/event/data lines, in that order, separated from the next event
// by a blank line.
func TestSSE_FrameFormat(t *testing.T) {
	rr := httptest.NewRecorder()
	if err := writeSSEEvent(rr, Event{ID: "42", Name: "comment.created", ArtifactID: "a1", OccurredAt: time.Unix(1700000000, 0).UTC()}, "42"); err != nil {
		t.Fatal(err)
	}
	sc := bufio.NewScanner(strings.NewReader(rr.Body.String()))
	var lines []string
	for sc.Scan() {
		lines = append(lines, sc.Text())
	}
	if len(lines) < 3 {
		t.Fatalf("expected at least 3 lines, got %d: %v", len(lines), lines)
	}
	if lines[0] != "id: 42" || lines[1] != "event: comment.created" || !strings.HasPrefix(lines[2], "data: ") {
		t.Fatalf("unexpected frame layout: %v", lines)
	}
}

// TestCommentsStream_Resume checks that a client reconnecting with the
// Last-Event-ID it got first receives what it missed, then the live events,
// each once, and that an id from another server process or garbage does not
// hide new events.
func TestCommentsStream_Resume(t *testing.T) {
	_, ts := testServer(t)
	admin := login(t, ts.URL, "admin@example.com", "admin-password")
	aid := createArtifact(t, admin, "demo", false)
	other := createArtifact(t, admin, "other", false)
	comment := func(artifact, body string) {
		t.Helper()
		admin.mustDo("POST", "/api/artifacts/"+artifact+"/comments", map[string]any{"body": body}, nil, http.StatusCreated)
	}
	type frame struct{ id, name, body string }
	open := func(lastEventID string) (next func() frame) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		t.Cleanup(cancel)
		req, _ := http.NewRequestWithContext(ctx, "GET", ts.URL+"/api/artifacts/"+aid+"/comments/stream", nil)
		req.Header.Set("Authorization", "Bearer "+admin.token)
		if lastEventID != "" {
			req.Header.Set("Last-Event-ID", lastEventID)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { resp.Body.Close() })
		br := bufio.NewReader(resp.Body)
		if line, err := br.ReadString('\n'); err != nil || !strings.HasPrefix(line, ": watching") {
			t.Fatalf("stream start: %q %v", line, err)
		}
		return func() frame {
			t.Helper()
			var f frame
			for {
				line, err := br.ReadString('\n')
				if err != nil {
					t.Fatalf("stream read: %v", err)
				}
				line = strings.TrimRight(line, "\n")
				switch {
				case strings.HasPrefix(line, "id: "):
					f.id = strings.TrimPrefix(line, "id: ")
				case strings.HasPrefix(line, "event: "):
					f.name = strings.TrimPrefix(line, "event: ")
				case strings.HasPrefix(line, "data: "):
					var env struct {
						Data struct{ Body string }
					}
					json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &env)
					f.body = env.Data.Body
				case line == "" && f.id != "":
					return f
				}
			}
		}
	}
	// ready reads the replayed events up to the ready frame, whose id it
	// returns: the subscription is open, live events follow.
	ready := func(next func() frame) (replayed []string, cursor string) {
		t.Helper()
		for {
			f := next()
			if f.name == "ready" {
				return replayed, f.id
			}
			replayed = append(replayed, f.body)
		}
	}

	next := open("")
	if got, _ := ready(next); got != nil {
		t.Fatalf("replayed without a Last-Event-ID: %v", got)
	}
	comment(aid, "one")
	first := next()
	if first.body != "one" || !strings.Contains(first.id, ".") {
		t.Fatalf("first frame: %+v, want a cursor id", first)
	}

	// Missed while disconnected, then live.
	comment(aid, "two")
	comment(other, "elsewhere")
	comment(aid, "three")
	next = open(first.id)
	got, _ := ready(next)
	comment(aid, "four")
	last := next()
	if got = append(got, last.body); !slices.Equal(got, []string{"two", "three", "four"}) {
		t.Fatalf("resumed: %v", got)
	}

	// A bare event id, from older clients, is this process's.
	bare := first.id[strings.Index(first.id, ".")+1:]
	if got, _ := ready(open(bare)); !slices.Equal(got, []string{"two", "three", "four"}) {
		t.Fatalf("resumed from bare id %s: %v", bare, got)
	}

	// From before a restart: everything this process logged is new.
	for _, id := range []string{"0badc0de." + bare, "999999"} {
		if got, _ := ready(open(id)); !slices.Equal(got, []string{"one", "two", "three", "four"}) {
			t.Fatalf("resumed from %s: %v", id, got)
		}
	}

	// Garbage: live events only, nothing hidden.
	next = open("garbage")
	if got, _ := ready(next); got != nil {
		t.Fatalf("replayed after a garbage id: %v", got)
	}
	comment(aid, "five")
	if f := next(); f.body != "five" {
		t.Fatalf("after a garbage id: %+v", f)
	}

	// From the last cursor seen: what came after it, then live.
	next = open(last.id)
	got, _ = ready(next)
	comment(aid, "six")
	if got = append(got, next().body); !slices.Equal(got, []string{"five", "six"}) {
		t.Fatalf("resumed from the last cursor: %v", got)
	}

	// A client that saw no event resumes from the ready frame's id.
	_, cursor := ready(open(""))
	comment(aid, "seven")
	if got, _ := ready(open(cursor)); !slices.Equal(got, []string{"seven"}) {
		t.Fatalf("resumed from the ready cursor %s: %v", cursor, got)
	}
}

// Live events are sent whatever their order: only those the replay sent
// are left out.
func TestCommentsStream_LiveOutOfOrder(t *testing.T) {
	s, ts := testServer(t)
	admin := login(t, ts.URL, "admin@example.com", "admin-password")
	aid := createArtifact(t, admin, "demo", false)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", ts.URL+"/api/artifacts/"+aid+"/comments/stream", nil)
	req.Header.Set("Authorization", "Bearer "+admin.token)
	req.Header.Set("Last-Event-ID", s.bus.cursor(s.bus.headSeq()))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	br := bufio.NewReader(resp.Body)
	readFrame := func() (id, name string) {
		t.Helper()
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				t.Fatalf("stream read: %v", err)
			}
			line = strings.TrimRight(line, "\n")
			switch {
			case strings.HasPrefix(line, "id: "):
				id = strings.TrimPrefix(line, "id: ")
			case strings.HasPrefix(line, "event: "):
				name = strings.TrimPrefix(line, "event: ")
			case line == "" && id != "":
				return id, name
			}
		}
	}
	if _, name := readFrame(); name != "ready" {
		t.Fatalf("first frame %s, want ready", name)
	}
	head := s.bus.headSeq()
	order := []uint64{head + 6, head + 5}
	for _, seq := range order {
		s.bus.Publish(Event{ID: strconv.FormatUint(seq, 10), Name: "comment.created", ArtifactID: aid, Data: json.RawMessage(`{}`)}, artifactTopic(aid))
	}
	for _, seq := range order {
		if id, _ := readFrame(); id != s.bus.cursor(seq) {
			t.Fatalf("got %s, want %s", id, s.bus.cursor(seq))
		}
	}
}
