package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/recorder"
)

func streamTestServer(t *testing.T) *Server {
	t.Helper()
	db, err := OpenDatabase(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(`INSERT INTO stations(id,name,slug,stream_url,description,mode,segment_minutes,auto_start,retention_days,created_at)
		VALUES(1,'Radio','radio','https://radio.example/mp3','Main','bypass',5,1,14,'x')`); err != nil {
		t.Fatal(err)
	}
	s := New(db, "", "", false)
	s.sessions["admin"] = session{user: User{Role: "admin"}, expires: time.Now().Add(time.Hour)}
	return s
}

func adminCall(t *testing.T, s *Server, method, path, body string) (int, map[string]any) {
	t.Helper()
	r := httptest.NewRequest(method, "http://example.test"+path, strings.NewReader(body))
	r.Header.Set("Origin", "http://example.test")
	r.AddCookie(&http.Cookie{Name: sessionCookie, Value: "admin"})
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

func TestExtraStreams(t *testing.T) {
	s := streamTestServer(t)
	s.Recorders = &fakeRecorder{}
	code, out := adminCall(t, s, http.MethodPost, "/api/stations/1/streams",
		`{"label":"AAC 128k","stream_url":"https://radio.example/aac","profile":"copy"}`)
	if code != http.StatusCreated || out["slug"] != "radio-aac-128k" {
		t.Fatalf("add: %d %v", code, out)
	}
	child := int64(out["id"].(float64))
	var name, url, description string
	var minutes, retention int
	var profile, label string
	var parent int64
	if err := s.DB.QueryRow(`SELECT s.name,s.stream_url,s.description,s.segment_minutes,s.retention_days,p.profile,l.label,l.parent_id
		FROM stations s JOIN station_profiles p ON p.station_id=s.id JOIN go_station_streams l ON l.station_id=s.id WHERE s.id=?`, child).
		Scan(&name, &url, &description, &minutes, &retention, &profile, &label, &parent); err != nil {
		t.Fatal(err)
	}
	if name != "Radio (AAC 128k)" || url != "https://radio.example/aac" || description != "Main" || minutes != 5 ||
		retention != 14 || profile != "copy" || label != "AAC 128k" || parent != 1 {
		t.Fatalf("child: %q %q %q %d %d %q %q %d", name, url, description, minutes, retention, profile, label, parent)
	}
	for _, body := range []string{
		`{"label":"AAC 128k","stream_url":"https://radio.example/other"}`, // same label
	} {
		if code, _ := adminCall(t, s, http.MethodPost, "/api/stations/1/streams", body); code != http.StatusConflict {
			t.Errorf("duplicate label: %d", code)
		}
	}
	for _, body := range []string{
		`{"label":"","stream_url":"https://radio.example/x"}`,
		`{"label":"x","stream_url":"ftp://radio.example/x"}`,
		`{"label":"x","stream_url":"https://user:pw@radio.example/x"}`,
		`{"label":"x","stream_url":"https://radio.example/x","profile":"nonsense"}`,
	} {
		if code, _ := adminCall(t, s, http.MethodPost, "/api/stations/1/streams", body); code != http.StatusBadRequest {
			t.Errorf("%s: %d", body, code)
		}
	}
	if code, _ := adminCall(t, s, http.MethodPost, "/api/stations/"+itoa(child)+"/streams",
		`{"label":"nested","stream_url":"https://radio.example/n"}`); code != http.StatusBadRequest {
		t.Errorf("stream of a stream accepted: %d", code)
	}
	// Starting the main station starts its stream too; stopping stops both.
	for _, action := range []struct {
		path    string
		desired int
	}{{"start", 1}, {"stop", 0}} {
		if code, _ := adminCall(t, s, http.MethodPost, "/api/stations/1/"+action.path, `{}`); code != http.StatusAccepted {
			t.Fatalf("%s: %d", action.path, code)
		}
		var both int
		_ = s.DB.QueryRow(`SELECT count(*) FROM go_station_intents WHERE desired=?`, action.desired).Scan(&both)
		if both != 2 {
			t.Fatalf("%s: %d intents", action.path, both)
		}
	}
	// A stream added while the station records starts with it.
	if code, _ := adminCall(t, s, http.MethodPost, "/api/stations/1/start", `{}`); code != http.StatusAccepted {
		t.Fatal("restart")
	}
	if code, out := adminCall(t, s, http.MethodPost, "/api/stations/1/streams", `{"label":"Backup","stream_url":"https://backup.example/mp3"}`); code != http.StatusCreated {
		t.Fatalf("backup: %d", code)
	} else {
		var desired int
		_ = s.DB.QueryRow(`SELECT desired FROM go_station_intents WHERE station_id=?`, int64(out["id"].(float64))).Scan(&desired)
		if desired != 1 {
			t.Fatal("new stream of a recording station not started")
		}
	}
	code, out = adminCall(t, s, http.MethodGet, "/api/stations", "")
	stations := out["stations"].([]any)
	if code != http.StatusOK || len(stations) != 3 {
		t.Fatalf("list: %d %v", code, out)
	}
	for _, raw := range stations {
		station := raw.(map[string]any)
		if station["slug"] == "radio-aac-128k" && (station["parent_id"] != float64(1) || station["stream_label"] != "AAC 128k") {
			t.Fatalf("link not listed: %v", station)
		}
	}
}

func itoa(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}

// A real recorder manager with a limit of one recorder: the second start is
// refused, the station shows why, and the running recorder is measured.
func TestRecorderCapacityLimit(t *testing.T) {
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}
	source := filepath.Join(t.TempDir(), "source.mp3")
	if out, err := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=440:duration=60",
		"-ac", "2", "-c:a", "libmp3lame", "-b:a", "128k", source).CombinedOutput(); err != nil {
		t.Fatalf("fixture: %v %s", err, out)
	}
	data, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	stream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		for offset := 0; offset < len(data); offset += 1600 {
			if _, err := w.Write(data[offset:min(offset+1600, len(data))]); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(100 * time.Millisecond):
			}
		}
	}))
	defer stream.Close()
	root := t.TempDir()
	db, err := OpenDatabase(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO stations(id,name,slug,stream_url,mode,segment_minutes,created_at) VALUES
		(1,'One','one',?,'bypass',1,'x'),(2,'Two','two',?,'bypass',1,'x');
		INSERT INTO station_profiles VALUES(1,'efficient')`, stream.URL, stream.URL); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	manager := recorder.NewManager(ctx, db, filepath.Join(root, "recordings"), "ffmpeg", "ffprobe")
	manager.AllowPrivate = true // the test streams are on loopback
	manager.Limits = recorder.Limits{MaxRecorders: 1}
	defer func() {
		cancel()
		stopCtx, stop := context.WithTimeout(context.Background(), 20*time.Second)
		defer stop()
		_ = manager.StopAll(stopCtx)
	}()
	s := New(db, filepath.Join(root, "recordings"), root, false)
	s.Recorders = manager
	s.sessions["admin"] = session{user: User{Role: "admin"}, expires: time.Now().Add(time.Hour)}
	if err := manager.Start(1); err != nil {
		t.Fatal(err)
	}
	if err := manager.Start(2); !errors.Is(err, recorder.ErrCapacity) {
		t.Fatalf("second recorder: %v", err)
	}
	// Through the durable intent, the refusal is shown on the station.
	if _, err := db.Exec(`INSERT INTO go_station_intents(station_id,desired,last_attempt,error) VALUES(2,1,0,'')`); err != nil {
		t.Fatal(err)
	}
	if err := s.reconcileRecorderIntents(ctx); err != nil {
		t.Fatal(err)
	}
	var message string
	_ = db.QueryRow(`SELECT error FROM go_station_intents WHERE station_id=2`).Scan(&message)
	if !strings.Contains(message, "capacity limit") {
		t.Fatalf("intent message: %q", message)
	}
	// After a few seconds the running recorder has a CPU and output figure.
	var usage map[string]any
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
		code, out := adminCall(t, s, http.MethodGet, "/api/capacity", "")
		if code != http.StatusOK {
			t.Fatalf("capacity: %d %v", code, out)
		}
		recorders := out["recorders"].([]any)
		if len(recorders) == 1 {
			usage = recorders[0].(map[string]any)
			if usage["output_kbps"].(float64) > 0 && usage["input_kbps"].(float64) == 128 && usage["cpu_percent"].(float64) >= 0 {
				if out["running"] != float64(1) || out["limits"].(map[string]any)["max_recorders"] != float64(1) {
					t.Fatalf("summary: %v", out)
				}
				return
			}
		}
	}
	t.Fatalf("no usage measured: %v", usage)
}

// /start_recording and /stop_recording handle a main station together with
// its extra streams, like the web interface's Start and Stop.
func TestTelegramRecordingCommandsIncludeExtraStreams(t *testing.T) {
	db, err := OpenDatabase(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO stations(id,name,slug,stream_url,created_at) VALUES(1,'Main','main','https://a.example/','x'),
		(2,'Main (HQ)','main-hq','https://b.example/','x'),(3,'Other','other','https://c.example/','x');
		INSERT INTO go_station_streams(station_id,parent_id,label) VALUES(2,1,'HQ');
		INSERT INTO go_station_intents(station_id,desired) VALUES(1,1),(2,1),(3,1)`); err != nil {
		t.Fatal(err)
	}
	initTelegramInbox(t, db, "admins")
	h := &TelegramCommands{Recorders: &fakeRecorder{state: "recording"}}
	desired := func(id int) (value int) {
		if err := db.QueryRow(`SELECT desired FROM go_station_intents WHERE station_id=?`, id).Scan(&value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	reply := handleReply(t, db, h, as(admin, "stop", "1"), nil)
	if desired(1) != 0 || desired(2) != 0 {
		t.Errorf("/stop_recording 1 (%q): main station desired=%d, extra stream desired=%d", reply.Text, desired(1), desired(2))
	}
	if _, err := db.Exec(`UPDATE go_station_intents SET desired=0 WHERE station_id<3`); err != nil {
		t.Fatal(err)
	}
	reply = handleReply(t, db, h, as(admin, "start", "1"), nil)
	if desired(1) != 1 || desired(2) != 1 {
		t.Errorf("/start_recording 1 (%q): main station desired=%d, extra stream desired=%d", reply.Text, desired(1), desired(2))
	}
	// An extra stream can still be stopped on its own.
	handleReply(t, db, h, as(admin, "stop", "2"), nil)
	if desired(1) != 1 || desired(2) != 0 || desired(3) != 1 {
		t.Errorf("/stop_recording 2: desired %d %d %d", desired(1), desired(2), desired(3))
	}
}
