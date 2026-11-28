package cli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/coder/websocket"

	"github.com/langtind/ctlkit/ctltest"
)

// liveServer speaks graphql-transport-ws as Tibber does: it waits for
// connection_init, acks, waits for subscribe, sends the readings and ends
// the subscription. got collects what the client sent.
type liveServer struct {
	readings []string
	// closeWith, when set, closes the connection with that code after the
	// ack instead of sending readings.
	closeWith websocket.StatusCode
	got       []map[string]any
	agents    []string
}

func (s *liveServer) start(t *testing.T, h *harness) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.agents = append(s.agents, r.Header.Get("User-Agent"))
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{"graphql-transport-ws"}})
		if err != nil {
			t.Errorf("accept: %v", err)
			return
		}
		defer func() { _ = conn.CloseNow() }()
		ctx := r.Context()
		read := func() map[string]any {
			_, data, err := conn.Read(ctx)
			if err != nil {
				t.Errorf("read: %v", err)
				return nil
			}
			var m map[string]any
			_ = json.Unmarshal(data, &m)
			s.got = append(s.got, m)
			return m
		}
		write := func(text string) { _ = conn.Write(ctx, websocket.MessageText, []byte(text)) }

		read()
		write(`{"type":"connection_ack"}`)
		if s.closeWith != 0 {
			_ = conn.Close(s.closeWith, "Forbidden")
			return
		}
		read()
		write(`{"type":"ping"}`)
		read()
		for _, reading := range s.readings {
			write(fmt.Sprintf(`{"id":"1","type":"next","payload":{"data":{"liveMeasurement":%s}}}`, reading))
		}
		write(`{"id":"1","type":"complete"}`)
		_, _, _ = conn.Read(ctx)
	}))
	t.Cleanup(srv.Close)
	h.wsURL = "ws" + strings.TrimPrefix(srv.URL, "http")
}

func reading(clock string, power, l1, l2, l3 float64) string {
	return fmt.Sprintf(`{"timestamp":"2026-10-12T%s.000+02:00","power":%g,"powerProduction":0,"accumulatedConsumption":12.5,"currentL1":%g,"currentL2":%g,"currentL3":%g,"voltagePhase1":230,"voltagePhase2":231,"voltagePhase3":229}`, clock, power, l1, l2, l3)
}

func TestLiveMarksAStepAndThePhaseItIsOn(t *testing.T) {
	h := newHarness(t)
	s := &liveServer{readings: []string{
		reading("15:00:00", 2000, 3, 3, 3),
		reading("15:00:10", 2050, 3, 3.2, 3),
		reading("15:00:20", 3100, 3, 7.8, 3.1),
		reading("15:00:30", 2040, 3, 3.1, 3),
	}}
	s.start(t, h)

	code, stdout, stderr := h.run("", "live", "--home", "strandgata", "--duration", "10s")
	if code != 0 {
		t.Fatalf("exit = %d, stderr = %q", code, stderr)
	}
	for _, want := range []string{
		"# Live at Strandgata 2\n\n- 15:00:00   2000 W  L1 3.0 A  L2 3.0 A  L3 3.0 A\n",
		"- 15:00:20   3100 W  L1 3.0 A  L2 7.8 A  L3 3.1 A  step +1050 W (2050 to 3100), most on L2 (+4.6 A)\n",
		"Readings: 4, from 15:00:00 to 15:00:30\n",
		"Power: lowest 2000 W, average 2298 W, highest 3100 W\n",
		"Steps of 300 W or more: 2\n\n- 15:00:20  +1050 W (2050 to 3100), most on L2 (+4.6 A)\n- 15:00:30  -1060 W (3100 to 2040), most on L2 (-4.7 A)\n",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout lacks %q:\n%s", want, stdout)
		}
	}
	if !strings.Contains(stderr, "Stops after 10s") {
		t.Errorf("stderr = %q", stderr)
	}

	if len(s.got) != 3 || s.got[0]["type"] != "connection_init" || s.got[1]["type"] != "subscribe" || s.got[2]["type"] != "pong" {
		t.Fatalf("sent = %v", s.got)
	}
	if token := s.got[0]["payload"].(map[string]any)["token"]; token != "stored-token" {
		t.Errorf("token = %v", token)
	}
	vars := s.got[1]["payload"].(map[string]any)["variables"].(map[string]any)
	if vars["home"] != "h-flat" {
		t.Errorf("variables = %v", vars)
	}
	if s.agents[0] != Name+"/1.2.3 (+https://github.com/langtind/"+Name+")" {
		t.Errorf("User-Agent = %q", s.agents[0])
	}
}

func TestLiveJSONIsOneDocument(t *testing.T) {
	h := newHarness(t)
	s := &liveServer{readings: []string{reading("15:00:00", 500, 1, 1, 1), reading("15:00:10", 1500, 1, 1, 5.3)}}
	s.start(t, h)

	code, stdout, stderr := h.run("", "live", "--home", "h-flat", "--json")
	var r liveReport
	ctltest.OneJSON(t, stdout, &r)
	if code != 0 || stderr != "" {
		t.Fatalf("exit = %d, stderr = %q", code, stderr)
	}
	if r.Readings != 2 || len(r.Items) != 2 || len(r.Steps) != 1 || r.Steps[0].Phase != "L3" || r.Steps[0].Change != 1000 ||
		r.First != "2026-10-12T15:00:00+02:00" || *r.MaxPower != 1500 {
		t.Errorf("report = %+v", r)
	}
}

func TestLiveNeedsALiveMeter(t *testing.T) {
	h := newHarness(t)
	code, stdout, _ := h.run("", "live", "--home", "fjell", "--json")
	var doc ctltest.ErrorDocument
	ctltest.OneJSON(t, stdout, &doc)
	if code != 3 || !strings.Contains(doc.Error.Message, "no live meter") || !strings.Contains(doc.Error.Hint, "usage") {
		t.Errorf("exit = %d, error = %+v", code, doc)
	}
}

func TestLiveRefusedByTibberIsAnAuthError(t *testing.T) {
	h := newHarness(t)
	s := &liveServer{closeWith: 4403}
	s.start(t, h)
	code, _, stderr := h.run("", "live", "--home", "h-flat")
	if code != 4 || !strings.Contains(stderr, "closed the live connection: Forbidden") {
		t.Errorf("exit = %d, stderr = %q", code, stderr)
	}
}

func TestLiveRefusesABadDuration(t *testing.T) {
	h := newHarness(t)
	for _, d := range []string{"soon", "-5m"} {
		if code, _, _ := h.run("", "live", "--home", "h-flat", "--duration", d); code != 2 {
			t.Errorf("--duration %s: exit = %d", d, code)
		}
	}
	if len(h.fake.Calls) != 0 {
		t.Errorf("calls = %d", len(h.fake.Calls))
	}
}
