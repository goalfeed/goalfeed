package iihf

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const gameBody = `{"tournamentId":781,"number":3,"homeTeamCode":"CAN","guestTeamCode":"SUI","state":{"status":"inPlay","statusText":"1st Period","homeScore":1,"guestScore":0,"overtime":false,"shootout":false}}`

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newTestClient(srv *httptest.Server, c *clock) *IIHFApiClient {
	cl := NewClient()
	cl.BaseURL = srv.URL
	cl.Now = c.now
	return cl
}

func TestClient_CachesEtagAndUserAgent(t *testing.T) {
	var hits, notModified int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		assert.Equal(t, UserAgent, r.Header.Get("User-Agent"))
		assert.Equal(t, "/tournaments/781/games/3", r.URL.Path)
		if r.Header.Get("If-None-Match") == `"v1"` {
			atomic.AddInt32(&notModified, 1)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"v1"`)
		_, _ = w.Write([]byte(gameBody))
	}))
	defer srv.Close()
	c := &clock{t: time.Unix(0, 0)}
	cl := newTestClient(srv, c)

	g, err := cl.GetGame(781, 3)
	require.NoError(t, err)
	assert.Equal(t, 1, g.State.HomeScore.Value)

	// Within 30 s: served from cache, no request.
	for i := 0; i < 5; i++ {
		c.add(5 * time.Second)
		_, err = cl.GetGame(781, 3)
		require.NoError(t, err)
	}
	assert.Equal(t, int32(1), atomic.LoadInt32(&hits))

	// After 30 s: conditional request, 304 reuses the body.
	c.add(10 * time.Second)
	g, err = cl.GetGame(781, 3)
	require.NoError(t, err)
	assert.Equal(t, 1, g.State.HomeScore.Value)
	assert.Equal(t, int32(2), atomic.LoadInt32(&hits))
	assert.Equal(t, int32(1), atomic.LoadInt32(&notModified))
}

func TestClient_ConcurrentCallersShareOneRequest(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		time.Sleep(20 * time.Millisecond)
		_, _ = w.Write([]byte(gameBody))
	}))
	defer srv.Close()
	cl := newTestClient(srv, &clock{t: time.Unix(0, 0)})
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _, _ = cl.GetGame(781, 3) }()
	}
	wg.Wait()
	assert.Equal(t, int32(1), atomic.LoadInt32(&hits))
}

func TestClient_ErrorsBackOff(t *testing.T) {
	var hits int32
	status := int32(http.StatusInternalServerError)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.WriteHeader(int(atomic.LoadInt32(&status)))
		_, _ = w.Write([]byte(gameBody))
	}))
	defer srv.Close()
	c := &clock{t: time.Unix(0, 0)}
	cl := newTestClient(srv, c)

	_, err := cl.GetGame(781, 3)
	require.Error(t, err)
	_, err = cl.GetGame(781, 3)
	assert.ErrorIs(t, err, ErrBackoff)
	assert.Equal(t, int32(1), atomic.LoadInt32(&hits))

	c.add(31 * time.Second)
	_, err = cl.GetGame(781, 3) // second failure: 60 s backoff
	require.Error(t, err)
	c.add(31 * time.Second)
	_, err = cl.GetGame(781, 3)
	assert.ErrorIs(t, err, ErrBackoff)
	assert.Equal(t, int32(2), atomic.LoadInt32(&hits))

	atomic.StoreInt32(&status, http.StatusOK)
	c.add(30 * time.Second)
	g, err := cl.GetGame(781, 3)
	require.NoError(t, err)
	assert.Equal(t, 3, g.Number)
}

func TestClient_NotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer srv.Close()
	cl := newTestClient(srv, &clock{t: time.Unix(0, 0)})
	_, err := cl.GetGame(781, 3)
	assert.True(t, errors.Is(err, ErrNotFound))
}

func TestClient_BadBodyIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<html>please wait</html>`))
	}))
	defer srv.Close()
	cl := newTestClient(srv, &clock{t: time.Unix(0, 0)})
	_, err := cl.GetGame(781, 3)
	assert.Error(t, err)
	_, err = cl.GetSchedule(781)
	assert.Error(t, err)
	_, err = cl.GetTournament(781)
	assert.Error(t, err)
}

func TestClient_ScheduleTTL(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		_, _ = w.Write([]byte(`{"tournamentId":781,"games":[]}`))
	}))
	defer srv.Close()
	c := &clock{t: time.Unix(0, 0)}
	cl := newTestClient(srv, c)
	cl.SetScheduleTTL(10 * time.Minute)
	_, err := cl.GetSchedule(781)
	require.NoError(t, err)
	c.add(9 * time.Minute)
	_, _ = cl.GetSchedule(781)
	assert.Equal(t, int32(1), atomic.LoadInt32(&hits))
	cl.SetScheduleTTL(time.Second) // floored to MinRefresh
	_, _ = cl.GetSchedule(781)
	assert.Equal(t, int32(2), atomic.LoadInt32(&hits))
	c.add(10 * time.Second)
	_, _ = cl.GetSchedule(781)
	assert.Equal(t, int32(2), atomic.LoadInt32(&hits))
}

func TestScoreMarshal(t *testing.T) {
	b, _ := Score{Value: 3, Valid: true}.MarshalJSON()
	assert.Equal(t, "3", string(b))
	b, _ = Score{}.MarshalJSON()
	assert.Equal(t, "null", string(b))
}
