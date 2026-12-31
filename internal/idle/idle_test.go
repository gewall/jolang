package idle

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestWrap_ZeroChangesNothing(t *testing.T) {
	rec := httptest.NewRecorder()
	r := httptest.NewRequestWithContext(t.Context(), "PUT", "/", strings.NewReader("x"))
	body := r.Body
	w, done := Wrap(rec, r, 0)
	done()
	if w != http.ResponseWriter(rec) || r.Body != body {
		t.Fatal("request changed although the limit is off")
	}
}

func TestWrap_CutsAStalledBodyButNotASteadyOne(t *testing.T) {
	const limit = 300 * time.Millisecond
	result := make(chan error, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w, done := Wrap(w, r, limit)
		defer done()
		_, err := io.ReadAll(r.Body)
		result <- err
		if err == nil {
			_, _ = io.WriteString(w, "ok")
			_ = http.NewResponseController(w).Flush() // reaches through Unwrap
		}
	}))
	defer srv.Close()

	send := func(chunks int, gap time.Duration) error {
		var d net.Dialer
		conn, err := d.DialContext(t.Context(), "tcp", srv.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		_, _ = io.WriteString(conn, "PUT / HTTP/1.1\r\nHost: x\r\nContent-Length: 6\r\n\r\n")
		for range chunks {
			_, _ = io.WriteString(conn, "x")
			time.Sleep(gap)
		}
		select {
		case err := <-result:
			return err
		case <-time.After(5 * time.Second):
			t.Fatal("handler still waiting")
			return nil
		}
	}
	if err := send(6, 80*time.Millisecond); err != nil { // slower in total than limit
		t.Errorf("steady body was cut: %v", err)
	}
	if err := send(3, 0); err == nil {
		t.Error("stalled body was accepted")
	}
}
