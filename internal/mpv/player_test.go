package mpv

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func setupMPVHelper(t *testing.T) (argsFile, commandsFile string) {
	t.Helper()
	dir := t.TempDir()
	script := filepath.Join(dir, "mpv")
	content := "#!/bin/sh\nexec \"$MPV_TEST_BINARY\" -test.run=TestMPVHelperProcess -- \"$@\"\n"
	if err := os.WriteFile(script, []byte(content), 0o700); err != nil {
		t.Fatal(err)
	}
	argsFile = filepath.Join(dir, "args")
	commandsFile = filepath.Join(dir, "commands")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("MPV_TEST_BINARY", os.Args[0])
	t.Setenv("MPV_HELPER", "1")
	t.Setenv("MPV_ARGS_FILE", argsFile)
	t.Setenv("MPV_COMMANDS_FILE", commandsFile)
	return argsFile, commandsFile
}

func TestPlayerRequiresAndUsesIPC(t *testing.T) {
	argsFile, commandsFile := setupMPVHelper(t)
	configHome := filepath.Join(t.TempDir(), "config")
	t.Setenv("XDG_CONFIG_HOME", configHome)

	player := New([]string{"--profile=anime"}, log.New(io.Discard, "", 0))
	player.timeout = 2 * time.Second
	playCtx, cancelPlay := context.WithCancel(t.Context())
	session, err := player.Play(playCtx, Stream{
		URL: "https://video.test/master.m3u8",
		Headers: map[string]string{
			"Referer":         "https://mkissa.to/watch?ids=4,5",
			"User-Agent":      "mpv-test",
			"X-Playback-Test": "first, second",
		},
		Subtitle: "https://sub.test/en.ass",
	}, "Frieren - Episode 4", 15)
	cancelPlay()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(session.Close)
	if id, err := session.Load(t.Context(), Stream{URL: "https://video.test/next.m3u8", Subtitle: "https://sub.test/next.ass"}, "Frieren - Episode 5", 0); err != nil || id != 99 || id == session.InitialEntryID() {
		t.Fatalf("replacement ID = %d, error = %v", id, err)
	}
	if err := session.ShowText(t.Context(), "Episode 5"); err != nil {
		t.Fatal(err)
	}
	session.Close()
	concrete := session.(*Session)
	select {
	case <-concrete.exited:
	default:
		t.Fatal("Close returned before mpv exited")
	}
	if concrete.cmd.ProcessState == nil {
		t.Fatal("Close returned before mpv was reaped")
	}
	args, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	joined := string(args)
	for _, expected := range []string{
		"--config=yes",
		"--config-dir=" + filepath.Join(configHome, "mpv"),
		"--profile=anime",
		"--idle=yes",
		"--force-window=no",
		"--input-ipc-server=",
	} {
		if !strings.Contains(joined, expected) {
			t.Errorf("mpv args %q do not contain %q", joined, expected)
		}
	}
	for _, unexpected := range []string{"--sub-file", "--start", "--http-header-fields", "master.m3u8"} {
		if strings.Contains(joined, unexpected) {
			t.Errorf("mpv started with per-file argument %q: %s", unexpected, joined)
		}
	}
	commands, err := os.ReadFile(commandsFile)
	if err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{
		"mpv-version", "define-section", "Shift+N", "Shift+P", "Shift+S", "loadfile",
		`"options":{"force-media-title":"Frieren - Episode 4",` +
			`"http-header-fields":"Referer: https://mkissa.to/watch?ids=4\\,5,User-Agent: mpv-test,X-Playback-Test: first\\, second",` +
			`"start":"15.000","sub-file":"https://sub.test/en.ass"}`,
		`"options":{"force-media-title":"Frieren - Episode 5","http-header-fields-clr":"",` +
			`"start":"0.000","sub-file":"https://sub.test/next.ass"}`,
		"master.m3u8", "next.m3u8", "show-text",
	} {
		if !strings.Contains(string(commands), expected) {
			t.Errorf("mpv commands %q do not contain %q", commands, expected)
		}
	}
	if strings.Contains(string(commands), `"command":["set_property","http-header-fields"`) {
		t.Errorf("Load set session-wide headers: %s", commands)
	}
	firstLoad := strings.Index(string(commands), `"name":"loadfile"`)
	if firstLoad < 0 {
		t.Fatalf("IPC did not load the first file: %s", commands)
	}
	for _, prop := range []string{"time-pos", "duration"} {
		if !strings.Contains(string(commands[:firstLoad]), `,"`+prop+`"]`) {
			t.Errorf("observer for %s not installed before load: %s", prop, commands)
		}
	}
}

func TestPlayerTimesOutAndCleansUpStalledInitialLoad(t *testing.T) {
	argsFile, _ := setupMPVHelper(t)
	pidFile := filepath.Join(t.TempDir(), "stalled-pid")
	t.Setenv("MPV_STALLED_PID_FILE", pidFile)
	player := New(nil, nil)
	player.timeout = time.Second
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	session, err := player.Play(ctx, Stream{URL: "https://video.test/master.m3u8"}, "Stalled load", 0)
	if session != nil {
		session.Close()
		t.Fatal("Play returned a session for an unfinished initial load")
	}
	if !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil || !strings.Contains(err.Error(), "load initial file") {
		t.Fatalf("Play error = %v, caller context = %v; want the startup deadline during initial load", err, ctx.Err())
	}
	pidBytes, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(string(pidBytes))
	if err != nil || pid <= 0 {
		t.Fatalf("invalid helper pid %q", pidBytes)
	}
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("mpv process %d was not reaped: %v", pid, err)
	}
	args, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	for _, arg := range strings.Split(string(args), "\n") {
		if socket, ok := strings.CutPrefix(arg, "--input-ipc-server="); ok {
			if _, err := os.Stat(socket); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("mpv IPC socket was not removed: %v", err)
			}
			return
		}
	}
	t.Fatal("missing mpv IPC socket argument")
}

func TestPlayerPreservesHTTPHeadersWithRealMPV(t *testing.T) {
	if _, err := exec.LookPath("mpv"); err != nil {
		t.Skip("mpv is not installed")
	}
	for _, name := range []string{"http_proxy", "https_proxy", "all_proxy", "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY"} {
		t.Setenv(name, "")
	}
	requests := make(chan http.Header, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case requests <- r.Header.Clone():
		default:
		}
		// Only the request matters; do not load or play any media.
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()
	headers := map[string]string{
		"Referer":         server.URL + "/watch?ids=4,5",
		"User-Agent":      "mpv-test",
		"X-Playback-Test": "first, second",
		"X-Secondary":     "first",
	}
	player := New([]string{
		"--vo=null", "--ao=null", "--no-video", "--no-audio",
		"--load-scripts=no", "--ytdl=no", "--network-timeout=2",
	}, nil)
	player.configDir = t.TempDir()
	if err := os.WriteFile(filepath.Join(player.configDir, "mpv.conf"), []byte("http-header-fields=X-Stale: stale\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	player.timeout = 3 * time.Second
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	session, err := player.Play(ctx, Stream{URL: server.URL + "/media", Headers: headers}, "Header regression", 0)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	id := session.InitialEntryID()
	for i, fields := range []map[string]string{headers, {
		"X-Playback-Test": `alternate\path\, second,\`,
		"X-Secondary":     `last\`,
	}, nil} {
		if i > 0 {
			id, err = session.Load(ctx, Stream{URL: server.URL + "/media", Headers: fields}, "Replacement", 0)
			if err != nil {
				t.Fatal(err)
			}
		}
		select {
		case got := <-requests:
			for name := range headers {
				if want, found := fields[name]; found {
					if values := got.Values(name); !slices.Equal(values, []string{want}) {
						t.Errorf("HTTP %s = %q, want [%q]", name, values, want)
					}
				} else if name != "User-Agent" && len(got.Values(name)) != 0 {
					t.Errorf("HTTP %s carried over from prior load: %q", name, got.Values(name))
				}
			}
			if values := got.Values("X-Stale"); len(values) != 0 {
				t.Errorf("previous HTTP headers were not reset: X-Stale = %q", values)
			}
		case <-ctx.Done():
			t.Fatalf("waiting for local mpv HTTP request: %v", ctx.Err())
		}
		var ended Event
		for ended.Type != EventEndFile {
			select {
			case event, ok := <-session.Events():
				if !ok {
					t.Fatal("mpv closed the event stream")
				}
				ended = event
			case <-ctx.Done():
				t.Fatal("mpv did not report the failed load")
			}
		}
		if ended.Reason != "error" || ended.EntryID != id || ended.Error == "" {
			t.Fatalf("failed load event = %+v, want entry %d", ended, id)
		}
		data, err := session.(*Session).command(ctx, "get_property", "http-header-fields")
		if err != nil {
			t.Fatal(err)
		}
		var configured []string
		if err := json.Unmarshal(data, &configured); err != nil || !slices.Equal(configured, []string{"X-Stale: stale"}) {
			t.Fatalf("HTTP header option after entry ended = %s, want configured header (decode error: %v)", data, err)
		}
	}
}

func TestPlayerScopesSubtitlesAndEventsWithRealMPV(t *testing.T) {
	if _, err := exec.LookPath("mpv"); err != nil {
		t.Skip("mpv is not installed")
	}
	dir := t.TempDir()
	media := filepath.Join(dir, "video.y4m")
	frame := append([]byte("FRAME\n"), make([]byte, 16*16*3/2)...)
	video := append([]byte("YUV4MPEG2 W16 H16 F1:1 Ip A1:1 C420jpeg\n"), bytes.Repeat(frame, 5)...)
	if err := os.WriteFile(media, video, 0o600); err != nil {
		t.Fatal(err)
	}
	first, second := filepath.Join(dir, "first, subtitle.srt"), filepath.Join(dir, "second.srt")
	for _, subtitle := range []string{first, second} {
		if err := os.WriteFile(subtitle, []byte("1\n00:00:00,000 --> 00:00:02,000\nTest subtitle\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	player := New([]string{"--vo=null", "--ao=null", "--pause", "--ytdl=no", "--load-scripts=no", "--sub-auto=no"}, nil)
	player.configDir = dir
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	session, err := player.Play(ctx, Stream{URL: media, Subtitle: first}, "First", 0)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	expect := func(typ EventType, id int64) Event {
		t.Helper()
		for {
			select {
			case event, ok := <-session.Events():
				if !ok {
					t.Fatal("mpv closed the event stream")
				}
				if event.Type == typ {
					if event.EntryID != id {
						t.Fatalf("event = %+v, want entry %d", event, id)
					}
					return event
				}
			case <-ctx.Done():
				t.Fatalf("waiting for event %v for entry %d: %v", typ, id, ctx.Err())
			}
		}
	}
	id := session.InitialEntryID()
	for i, subtitle := range []string{first, second, ""} {
		if i > 0 {
			next, err := session.Load(ctx, Stream{URL: media, Subtitle: subtitle}, "Next", 0)
			if err != nil || next == id || next == 0 {
				t.Fatalf("replacement ID = %d (prior %d), error = %v", next, id, err)
			}
			if ended := expect(EventEndFile, id); ended.Reason != "stop" {
				t.Fatalf("replacement end event = %+v", ended)
			}
			id = next
		}
		expect(EventStartFile, id)
		expect(EventFileLoaded, id)
		expect(EventDuration, id)
		data, err := session.(*Session).command(ctx, "get_property", "track-list")
		if err != nil {
			t.Fatal(err)
		}
		var tracks []struct {
			Type string `json:"type"`
			File string `json:"external-filename"`
		}
		if err := json.Unmarshal(data, &tracks); err != nil {
			t.Fatal(err)
		}
		var subtitles []string
		for _, track := range tracks {
			if track.Type == "sub" {
				subtitles = append(subtitles, track.File)
			}
		}
		if (subtitle == "" && len(subtitles) != 0) || (subtitle != "" && !slices.Equal(subtitles, []string{subtitle})) {
			t.Fatalf("subtitle tracks = %q, want only %q", subtitles, subtitle)
		}
	}
	for _, args := range [][]any{{"set_property", "speed", 20}, {"set_property", "pause", false}} {
		if _, err := session.(*Session).command(ctx, args...); err != nil {
			t.Fatal(err)
		}
	}
	if ended := expect(EventEndFile, id); ended.Reason != "eof" {
		t.Fatalf("natural end event = %+v", ended)
	}
	if data, err := session.(*Session).command(ctx, "get_property", "force-window"); err != nil || string(data) != "true" {
		t.Fatalf("force-window after first load = %s, error = %v; want yes so the idle window stays open", data, err)
	}
}

func TestSessionMapsIPCEvents(t *testing.T) {
	session, server := protocolSession(t)
	var logs bytes.Buffer
	session.logger.SetOutput(&logs)
	encoder := json.NewEncoder(server)
	tests := []struct {
		name    string
		message map[string]any
		want    Event
	}{
		{name: "start file", message: map[string]any{"event": "start-file", "playlist_entry_id": 31}, want: Event{Type: EventStartFile, EntryID: 31}},
		{name: "file loaded", message: map[string]any{"event": "file-loaded"}, want: Event{Type: EventFileLoaded, EntryID: 31}},
		{name: "next", message: map[string]any{"event": "client-message", "args": []string{"tarragon-next"}}, want: Event{Type: EventNext}},
		{name: "previous", message: map[string]any{"event": "client-message", "args": []string{"tarragon-previous"}}, want: Event{Type: EventPrevious}},
		{name: "skip", message: map[string]any{"event": "client-message", "args": []string{"tarragon-skip"}}, want: Event{Type: EventSkip, EntryID: 31}},
		{name: "position", message: map[string]any{"event": "property-change", "name": "time-pos", "data": 12.5}, want: Event{Type: EventPosition, EntryID: 31, Value: 12.5}},
		{name: "duration", message: map[string]any{"event": "property-change", "name": "duration", "data": 24.5}, want: Event{Type: EventDuration, EntryID: 31, Value: 24.5}},
		{name: "end file", message: map[string]any{"event": "end-file", "reason": "eof", "playlist_entry_id": 31}, want: Event{Type: EventEndFile, EntryID: 31, Reason: "eof"}},
		{name: "start failing file", message: map[string]any{"event": "start-file", "playlist_entry_id": 32}, want: Event{Type: EventStartFile, EntryID: 32}},
		{name: "end file error", message: map[string]any{"event": "end-file", "reason": "error", "file_error": "loading failed", "playlist_entry_id": 32}, want: Event{Type: EventEndFile, EntryID: 32, Reason: "error", Error: "loading failed"}},
		{name: "playlist redirect", message: map[string]any{"event": "end-file", "reason": "redirect", "playlist_entry_id": 33, "playlist_insert_id": 34, "playlist_insert_num_entries": 2}, want: Event{Type: EventEndFile, EntryID: 33, Reason: "redirect", InsertID: 34, InsertCount: 2}},
		{name: "shutdown", message: map[string]any{"event": "shutdown"}, want: Event{Type: EventShutdown}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			switch test.want.Type {
			case EventFileLoaded, EventStartFile, EventDuration, EventShutdown:
				var data any = 999 // Ignore values without a loaded entry.
				if test.want.Type == EventDuration {
					data = nil // An unavailable property is not a zero position.
				}
				if err := encoder.Encode(map[string]any{"event": "property-change", "name": "time-pos", "data": data}); err != nil {
					t.Fatal(err)
				}
			}
			if err := encoder.Encode(test.message); err != nil {
				t.Fatal(err)
			}
			select {
			case got := <-session.Events():
				if got != test.want {
					t.Fatalf("event = %#v, want %#v", got, test.want)
				}
			case <-time.After(time.Second):
				t.Fatal("timed out waiting for event")
			}
		})
	}
	if !strings.Contains(logs.String(), `mpv event=end-file reason=error error="loading failed"`) {
		t.Errorf("end-file log does not include the IPC error: %q", logs.String())
	}
}

func TestSessionPreservesTelemetryBeforeEOF(t *testing.T) {
	session, server := protocolSession(t)
	eventsWritten := make(chan error, 1)
	protocolDone := make(chan error, 1)
	go func() {
		encoder := json.NewEncoder(server)
		for _, message := range []map[string]any{
			{"event": "start-file", "playlist_entry_id": 1},
			{"event": "file-loaded"},
			{"event": "property-change", "name": "time-pos", "data": 12.5},
			{"event": "property-change", "name": "duration", "data": 24.5},
			{"event": "end-file", "reason": "eof", "playlist_entry_id": 1},
		} {
			if err := encoder.Encode(message); err != nil {
				eventsWritten <- err
				return
			}
		}
		eventsWritten <- nil

		scanner := bufio.NewScanner(server)
		if !scanner.Scan() {
			protocolDone <- scanner.Err()
			return
		}
		var request struct {
			RequestID int `json:"request_id"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &request); err != nil {
			protocolDone <- err
			return
		}
		protocolDone <- encoder.Encode(map[string]any{"request_id": request.RequestID, "error": "success"})
	}()

	if err := <-eventsWritten; err != nil {
		t.Fatal(err)
	}
	if _, err := session.command(t.Context(), "get_property", "path"); err != nil {
		t.Fatal(err)
	}
	if err := <-protocolDone; err != nil {
		t.Fatal(err)
	}

	want := []Event{
		{Type: EventStartFile, EntryID: 1},
		{Type: EventFileLoaded, EntryID: 1},
		{Type: EventPosition, EntryID: 1, Value: 12.5},
		{Type: EventDuration, EntryID: 1, Value: 24.5},
		{Type: EventEndFile, EntryID: 1, Reason: "eof"},
	}
	for _, expected := range want {
		select {
		case got := <-session.Events():
			if got != expected {
				t.Fatalf("event = %#v, want %#v", got, expected)
			}
		case <-time.After(time.Second):
			t.Fatalf("timed out waiting for event %#v", expected)
		}
	}
}

func TestSessionPreservesControlEventsUnderTelemetryPressure(t *testing.T) {
	session, server := protocolSession(t)
	eventsWritten := make(chan error, 1)
	protocolDone := make(chan error, 1)
	go func() {
		encoder := json.NewEncoder(server)
		for _, message := range []map[string]any{
			{"event": "start-file", "playlist_entry_id": 1},
			{"event": "file-loaded"},
		} {
			if err := encoder.Encode(message); err != nil {
				eventsWritten <- err
				return
			}
		}
		for index := 0; index <= 2_000; index++ {
			name := "time-pos"
			if index%2 == 1 {
				name = "duration"
			}
			if err := encoder.Encode(map[string]any{"event": "property-change", "name": name, "data": index}); err != nil {
				eventsWritten <- err
				return
			}
		}
		for _, message := range []map[string]any{
			{"event": "end-file", "reason": "stop", "playlist_entry_id": 1},
			{"event": "shutdown"},
			{"event": "client-message", "args": []string{"tarragon-next"}},
			{"event": "client-message", "args": []string{"tarragon-previous"}},
			{"event": "client-message", "args": []string{"tarragon-skip"}},
		} {
			if err := encoder.Encode(message); err != nil {
				eventsWritten <- err
				return
			}
		}
		eventsWritten <- nil

		scanner := bufio.NewScanner(server)
		if !scanner.Scan() {
			protocolDone <- scanner.Err()
			return
		}
		var request struct {
			RequestID int `json:"request_id"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &request); err != nil {
			protocolDone <- err
			return
		}
		protocolDone <- encoder.Encode(map[string]any{"request_id": request.RequestID, "error": "success"})
	}()

	select {
	case err := <-eventsWritten:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("IPC reader blocked by event delivery")
	}
	if _, err := session.command(t.Context(), "get_property", "path"); err != nil {
		t.Fatal(err)
	}
	if err := <-protocolDone; err != nil {
		t.Fatal(err)
	}

	want := []EventType{EventStartFile, EventFileLoaded, EventEndFile, EventShutdown, EventNext, EventPrevious, EventSkip}
	var got []EventType
	var telemetry []Event
	deadline := time.After(time.Second)
	for len(got) < len(want) {
		select {
		case event := <-session.Events():
			if isTelemetry(event) {
				telemetry = append(telemetry, event)
			} else {
				if event.Type == EventEndFile && len(telemetry) != 2 {
					t.Fatalf("end-file arrived before the surviving telemetry: %+v", telemetry)
				}
				got = append(got, event.Type)
			}
		case <-deadline:
			t.Fatalf("control events = %v, want %v", got, want)
		}
	}
	for index := range want {
		if got[index] != want[index] {
			t.Fatalf("control events = %v, want %v", got, want)
		}
	}
	wantTelemetry := []Event{
		{Type: EventDuration, EntryID: 1, Value: 1999},
		{Type: EventPosition, EntryID: 1, Value: 2000},
	}
	if !slices.Equal(telemetry, wantTelemetry) {
		t.Fatalf("telemetry = %+v, want %+v", telemetry, wantTelemetry)
	}
}

func TestSessionCleansPendingCommands(t *testing.T) {
	session, server := protocolSession(t)
	requestRead := make(chan struct{}, 2)
	closeServer := make(chan struct{})
	go func() {
		scanner := bufio.NewScanner(server)
		for range 2 {
			if !scanner.Scan() {
				return
			}
			requestRead <- struct{}{}
		}
		<-closeServer
		_ = server.Close()
	}()

	ctx, cancel := context.WithCancel(t.Context())
	first := make(chan error, 1)
	go func() {
		_, err := session.command(ctx, "get_property", "path")
		first <- err
	}()
	<-requestRead
	cancel()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled command error = %v", err)
	}
	assertNoPending(t, session)

	second := make(chan error, 1)
	go func() {
		_, err := session.command(t.Context(), "get_property", "duration")
		second <- err
	}()
	<-requestRead
	close(closeServer)
	if err := <-second; err == nil || !strings.Contains(err.Error(), "mpv IPC closed") {
		t.Fatalf("closed IPC command error = %v", err)
	}
	assertNoPending(t, session)
}

func TestSessionDeliversQueuedEventsAfterIPCEnds(t *testing.T) {
	session, server := protocolSession(t)
	encoder := json.NewEncoder(server)
	for _, message := range []map[string]any{
		{"event": "start-file", "playlist_entry_id": 1},
		{"event": "file-loaded"},
		{"event": "property-change", "name": "time-pos", "data": 42.5},
		{"event": "end-file", "reason": "eof", "playlist_entry_id": 1},
		{"event": "shutdown"},
	} {
		if err := encoder.Encode(message); err != nil {
			t.Fatal(err)
		}
	}
	// The consumer is still reading, so ending IPC must not discard events
	// that mpv already reported.
	if err := server.Close(); err != nil {
		t.Fatal(err)
	}

	want := []Event{
		{Type: EventStartFile, EntryID: 1},
		{Type: EventFileLoaded, EntryID: 1},
		{Type: EventPosition, EntryID: 1, Value: 42.5},
		{Type: EventEndFile, EntryID: 1, Reason: "eof"},
		{Type: EventShutdown},
	}
	for _, expected := range want {
		select {
		case got, ok := <-session.Events():
			if !ok {
				t.Fatalf("event channel closed before %#v", expected)
			}
			if got != expected {
				t.Fatalf("event = %#v, want %#v", got, expected)
			}
		case <-time.After(time.Second):
			t.Fatalf("timed out waiting for event %#v", expected)
		}
	}
	select {
	case _, ok := <-session.Events():
		if ok {
			t.Fatal("event channel produced an unexpected event")
		}
	case <-time.After(time.Second):
		t.Fatal("event channel was not closed after IPC ended")
	}
}

func TestReliableEventOverflowTerminatesSession(t *testing.T) {
	client, server := net.Pipe()
	defer server.Close()
	var logs bytes.Buffer
	session := newSession(client, nil, "", log.New(&logs, "", 0))
	go session.dispatchEvents()
	go session.readIPC()

	encoder := json.NewEncoder(server)
	for range eventQueueLimit + 2 {
		if err := encoder.Encode(map[string]any{"event": "client-message", "args": []string{"tarragon-next"}}); err != nil {
			break
		}
	}
	select {
	case <-session.readerDone:
	case <-time.After(time.Second):
		t.Fatal("overflow did not terminate IPC reader")
	}
	select {
	case <-session.eventDone:
	case <-time.After(time.Second):
		t.Fatal("overflow did not terminate event dispatcher")
	}
	if !strings.Contains(logs.String(), "reliable event queue overflow") {
		t.Fatalf("overflow log = %q", logs.String())
	}
	if _, ok := <-session.Events(); ok {
		t.Fatal("Events remained open after overflow")
	}
}

func TestCommandWriteHonorsContext(t *testing.T) {
	client, server := net.Pipe()
	t.Cleanup(func() {
		_ = client.Close()
		_ = server.Close()
	})
	session := newSession(client, nil, "", log.New(io.Discard, "", 0))
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Millisecond)
	defer cancel()
	started := time.Now()
	_, err := session.command(ctx, "quit")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("command error = %v, want deadline exceeded", err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("blocked socket write took %v", elapsed)
	}
	assertNoPending(t, session)
}

func TestSessionCloseKillsAndReapsAfterQuitAcknowledgement(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestCloseHelperProcess$")
	cmd.Env = append(os.Environ(), "MPV_CLOSE_HELPER=1")
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	client, server := net.Pipe()
	session := newSession(client, cmd, "", log.New(io.Discard, "", 0))
	session.closeTimeout = 50 * time.Millisecond
	go session.dispatchEvents()
	go session.readIPC()
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	go session.wait(exited)

	quitAcknowledged := make(chan error, 1)
	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		defer server.Close()
		scanner := bufio.NewScanner(server)
		if !scanner.Scan() {
			quitAcknowledged <- scanner.Err()
			return
		}
		var request struct {
			Command   []string `json:"command"`
			RequestID int      `json:"request_id"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &request); err != nil {
			quitAcknowledged <- err
			return
		}
		if len(request.Command) != 1 || request.Command[0] != "quit" {
			quitAcknowledged <- errors.New("expected quit command")
			return
		}
		encoder := json.NewEncoder(server)
		if err := encoder.Encode(map[string]any{"event": "end-file", "reason": "eof"}); err != nil {
			quitAcknowledged <- err
			return
		}
		if err := encoder.Encode(map[string]any{"event": "client-message", "args": []string{"tarragon-next"}}); err != nil {
			quitAcknowledged <- err
			return
		}
		quitAcknowledged <- encoder.Encode(map[string]any{"request_id": request.RequestID, "error": "success"})
		for scanner.Scan() {
		}
	}()

	session.Close()
	if err := <-quitAcknowledged; err != nil {
		t.Fatal(err)
	}
	if cmd.ProcessState == nil {
		t.Fatal("Close did not reap process")
	}
	select {
	case <-session.exited:
	default:
		t.Fatal("Close returned before process termination")
	}
	select {
	case <-serverDone:
	case <-time.After(time.Second):
		t.Fatal("IPC server did not observe connection close")
	}
	if _, ok := <-session.Events(); ok {
		t.Fatal("Close returned before Events closed")
	}
	select {
	case <-session.readerDone:
	default:
		t.Fatal("Close returned before IPC reader stopped")
	}
	select {
	case <-session.eventDone:
	default:
		t.Fatal("Close returned before event dispatcher stopped")
	}

	started := time.Now()
	session.Close()
	if elapsed := time.Since(started); elapsed > 25*time.Millisecond {
		t.Fatalf("second Close took %v", elapsed)
	}
}

func TestCloseHelperProcess(t *testing.T) {
	if os.Getenv("MPV_CLOSE_HELPER") != "1" {
		return
	}
	for {
		time.Sleep(time.Hour)
	}
}

func protocolSession(t *testing.T) (*Session, net.Conn) {
	t.Helper()
	client, server := net.Pipe()
	session := newSession(client, nil, "", log.New(io.Discard, "", 0))
	go session.dispatchEvents()
	go session.readIPC()
	t.Cleanup(func() {
		_ = server.Close()
		_ = client.Close()
		session.stopEvents()
		select {
		case <-session.readerDone:
		case <-time.After(time.Second):
			t.Error("IPC reader did not stop")
		}
		select {
		case <-session.eventDone:
		case <-time.After(time.Second):
			t.Error("event dispatcher did not stop")
		}
	})
	return session, server
}

func assertNoPending(t *testing.T, session *Session) {
	t.Helper()
	session.mu.Lock()
	defer session.mu.Unlock()
	if len(session.pending) != 0 {
		t.Fatalf("pending commands = %d, want 0", len(session.pending))
	}
}

func TestMPVHelperProcess(t *testing.T) {
	if os.Getenv("MPV_HELPER") != "1" {
		return
	}
	separator := 0
	for index, arg := range os.Args {
		if arg == "--" {
			separator = index + 1
			break
		}
	}
	args := os.Args[separator:]
	_ = os.WriteFile(os.Getenv("MPV_ARGS_FILE"), []byte(strings.Join(args, "\n")), 0o600)
	socket := ""
	for _, arg := range args {
		if strings.HasPrefix(arg, "--input-ipc-server=") {
			socket = strings.TrimPrefix(arg, "--input-ipc-server=")
		}
	}
	listener, err := net.Listen("unix", socket)
	if err != nil {
		os.Exit(2)
	}
	conn, err := listener.Accept()
	if err != nil {
		os.Exit(3)
	}
	scanner := bufio.NewScanner(conn)
	encoder := json.NewEncoder(conn)
	for scanner.Scan() {
		var request struct {
			Command   json.RawMessage `json:"command"`
			RequestID int             `json:"request_id"`
		}
		if json.Unmarshal(scanner.Bytes(), &request) != nil {
			os.Exit(5)
		}
		file, _ := os.OpenFile(os.Getenv("MPV_COMMANDS_FILE"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		_, _ = file.Write(append(append([]byte(nil), scanner.Bytes()...), '\n'))
		_ = file.Close()
		if pidFile := os.Getenv("MPV_STALLED_PID_FILE"); pidFile != "" && bytes.Contains(request.Command, []byte(`"name":"loadfile"`)) {
			if err := os.WriteFile(pidFile, []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
				os.Exit(6)
			}
			for {
				time.Sleep(time.Hour)
			}
		}
		var data any = "ok"
		switch {
		case bytes.Contains(request.Command, []byte("master.m3u8")):
			data = map[string]int{"playlist_entry_id": request.RequestID}
		case bytes.Contains(request.Command, []byte("next.m3u8")):
			data = nil
		case string(request.Command) == `["get_property","playlist"]`:
			data = []map[string]any{{"id": 99, "filename": "https://video.test/next.m3u8"}}
		}
		_ = encoder.Encode(map[string]any{"request_id": request.RequestID, "error": "success", "data": data})
		if string(request.Command) == `["quit"]` {
			break
		}
	}
	time.Sleep(10 * time.Millisecond)
	_ = conn.Close()
	_ = listener.Close()
	os.Exit(0)
}
