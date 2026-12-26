package iihf

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const gameBody = `{"tournamentId":781,"number":3,"homeTeamCode":"CAN","guestTeamCode":"SUI","state":{"status":"inPlay","statusText":"1st Period","homeScore":1,"guestScore":0,"overtime":false,"shootout":false}}`

// scheduledBody is the same game before it starts: not live, so 30 s.
const scheduledBody = `{"tournamentId":781,"number":3,"homeTeamCode":"CAN","guestTeamCode":"SUI","state":{"status":"scheduled","statusText":"","homeScore":0,"guestScore":0,"overtime":false,"shootout":false}}`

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
		_, _ = w.Write([]byte(scheduledBody))
	}))
	defer srv.Close()
	c := &clock{t: time.Unix(0, 0)}
	cl := newTestClient(srv, c)

	g, err := cl.GetGame(781, 3)
	require.NoError(t, err)
	assert.Equal(t, "scheduled", g.State.Status)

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
	assert.Equal(t, "scheduled", g.State.Status)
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

func TestGameRefresh_HeaderParsing(t *testing.T) {
	cases := []struct {
		name, body, cacheControl string
		want                     time.Duration
	}{
		{"live s-maxage=3", gameBody, "public, s-maxage=3, stale-while-revalidate=30", 3 * time.Second},
		{"live s-maxage=4", gameBody, "s-maxage=4", 4 * time.Second},
		{"live s-maxage=1 floored", gameBody, "s-maxage=1", LiveMinRefresh},
		{"live s-maxage=0 floored", gameBody, "no-cache, s-maxage=0", LiveMinRefresh},
		{"live s-maxage=30 capped", gameBody, "s-maxage=30", LiveMaxRefresh},
		{"live s-maxage wins over max-age", gameBody, "max-age=60, s-maxage=3", 3 * time.Second},
		{"live max-age fallback", gameBody, "public, max-age=4", 4 * time.Second},
		{"live upper-case and spaces", gameBody, " S-MAXAGE = 3 ", 3 * time.Second},
		{"live missing header", gameBody, "", LiveMaxRefresh},
		{"live unreadable value", gameBody, "s-maxage=soon", LiveMaxRefresh},
		{"live only stale-while-revalidate", gameBody, "stale-while-revalidate=30", LiveMaxRefresh},
		{"not live s-maxage=3", scheduledBody, "s-maxage=3", MinRefresh},
		{"not live missing header", scheduledBody, "", MinRefresh},
		{"bad body", `<html></html>`, "s-maxage=3", MinRefresh},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, GameRefresh([]byte(tc.body), tc.cacheControl))
		})
	}
}

func TestIsLiveStatus(t *testing.T) {
	for _, s := range []string{"inPlay", "INPLAY", "in_play", "live", " inPlay "} {
		assert.True(t, IsLiveStatus(s), s)
	}
	for _, s := range []string{"scheduled", "completed", "final", "", "intermission?"} {
		assert.False(t, IsLiveStatus(s), s)
	}
}

// liveServer answers the game URL with body and Cache-Control, honouring
// If-None-Match, and counts requests.
type liveServer struct {
	mu           sync.Mutex
	body         string
	cacheControl string
	status       int
	hits         int
}

func (l *liveServer) set(body, cacheControl string, status int) {
	l.mu.Lock()
	l.body, l.cacheControl, l.status = body, cacheControl, status
	l.mu.Unlock()
}

func (l *liveServer) count() int { l.mu.Lock(); defer l.mu.Unlock(); return l.hits }

func (l *liveServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.hits++
	if l.cacheControl != "" {
		w.Header().Set("Cache-Control", l.cacheControl)
	}
	if l.status != http.StatusOK {
		w.WriteHeader(l.status)
		return
	}
	etag := fmt.Sprintf(`"%x"`, len(l.body)+len(l.cacheControl))
	if r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("ETag", etag)
	_, _ = w.Write([]byte(l.body))
}

func TestClient_LiveGameFollowsSMaxAge(t *testing.T) {
	ls := &liveServer{}
	ls.set(gameBody, "public, s-maxage=3, stale-while-revalidate=30", http.StatusOK)
	srv := httptest.NewServer(ls)
	defer srv.Close()
	c := &clock{t: time.Unix(0, 0)}
	cl := newTestClient(srv, c)

	_, err := cl.GetGame(781, 3)
	require.NoError(t, err)
	assert.Equal(t, 1, ls.count())
	c.add(2 * time.Second)
	_, err = cl.GetGame(781, 3)
	require.NoError(t, err)
	assert.Equal(t, 1, ls.count(), "within 3 s: cached")
	c.add(time.Second)
	_, err = cl.GetGame(781, 3)
	require.NoError(t, err)
	assert.Equal(t, 2, ls.count(), "after 3 s: refreshed (304)")

	// s-maxage=1 is floored to 3 s.
	ls.set(gameBody, "s-maxage=1", http.StatusOK)
	c.add(3 * time.Second)
	_, _ = cl.GetGame(781, 3)
	assert.Equal(t, 3, ls.count())
	c.add(2 * time.Second)
	_, _ = cl.GetGame(781, 3)
	assert.Equal(t, 3, ls.count(), "1 s floored to 3 s")
	c.add(time.Second)
	_, _ = cl.GetGame(781, 3)
	assert.Equal(t, 4, ls.count())

	// s-maxage=30 while live is capped at 5 s.
	ls.set(gameBody, "s-maxage=30", http.StatusOK)
	c.add(3 * time.Second)
	_, _ = cl.GetGame(781, 3)
	assert.Equal(t, 5, ls.count())
	c.add(4 * time.Second)
	_, _ = cl.GetGame(781, 3)
	assert.Equal(t, 5, ls.count())
	c.add(time.Second)
	_, _ = cl.GetGame(781, 3)
	assert.Equal(t, 6, ls.count(), "30 s capped to 5 s while live")

	// The game ends: back to 30 s whatever the header says.
	ls.set(strings.Replace(gameBody, "inPlay", "completed", 1), "s-maxage=3", http.StatusOK)
	c.add(5 * time.Second)
	g, err := cl.GetGame(781, 3)
	require.NoError(t, err)
	assert.Equal(t, "completed", g.State.Status)
	assert.Equal(t, 7, ls.count())
	c.add(29 * time.Second)
	_, _ = cl.GetGame(781, 3)
	assert.Equal(t, 7, ls.count(), "not live: 30 s")
	c.add(time.Second)
	_, _ = cl.GetGame(781, 3)
	assert.Equal(t, 8, ls.count())
}

func TestClient_LiveGameBacksOffAfterErrors(t *testing.T) {
	ls := &liveServer{}
	ls.set(gameBody, "s-maxage=3", http.StatusOK)
	srv := httptest.NewServer(ls)
	defer srv.Close()
	c := &clock{t: time.Unix(0, 0)}
	cl := newTestClient(srv, c)

	_, err := cl.GetGame(781, 3)
	require.NoError(t, err)

	// The CDN starts failing: the live 3 s refresh gives way to the backoff
	// (30 s, then 60 s), exactly as before.
	ls.set(gameBody, "s-maxage=3", http.StatusBadGateway)
	c.add(3 * time.Second)
	_, err = cl.GetGame(781, 3)
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrBackoff)
	assert.Equal(t, 2, ls.count())
	for i := 0; i < 9; i++ {
		c.add(3 * time.Second)
		_, err = cl.GetGame(781, 3)
		assert.ErrorIs(t, err, ErrBackoff)
	}
	assert.Equal(t, 2, ls.count(), "no request during the 30 s backoff")
	c.add(3 * time.Second) // 30 s after the failure
	_, err = cl.GetGame(781, 3)
	require.Error(t, err)
	assert.Equal(t, 3, ls.count())
	c.add(59 * time.Second)
	_, err = cl.GetGame(781, 3)
	assert.ErrorIs(t, err, ErrBackoff, "second failure: 60 s")
	assert.Equal(t, 3, ls.count())

	// Recovery: the live refresh comes back.
	ls.set(gameBody, "s-maxage=3", http.StatusOK)
	c.add(time.Second)
	_, err = cl.GetGame(781, 3)
	require.NoError(t, err)
	assert.Equal(t, 4, ls.count())
	c.add(3 * time.Second)
	_, _ = cl.GetGame(781, 3)
	assert.Equal(t, 5, ls.count(), "recovered: back to the live 3 s refresh")
}

func TestClient_LiveGameUnreadableAnswerWaits30s(t *testing.T) {
	ls := &liveServer{}
	ls.set(gameBody, "s-maxage=3", http.StatusOK)
	srv := httptest.NewServer(ls)
	defer srv.Close()
	c := &clock{t: time.Unix(0, 0)}
	cl := newTestClient(srv, c)
	_, err := cl.GetGame(781, 3)
	require.NoError(t, err)

	// A 200 with a body that is not a game document (a bot-check page): an
	// error for the caller, and not re-asked every 3 s.
	ls.set(`<html>please wait</html>`, "s-maxage=3", http.StatusOK)
	c.add(3 * time.Second)
	_, err = cl.GetGame(781, 3)
	require.Error(t, err)
	assert.Equal(t, 2, ls.count())
	c.add(29 * time.Second)
	_, err = cl.GetGame(781, 3)
	require.Error(t, err)
	assert.Equal(t, 2, ls.count())
}
