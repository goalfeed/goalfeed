package iihf

import (
	"bufio"
	"errors"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	client "goalfeed/clients/leagues/iihf"
	"goalfeed/models"
	"goalfeed/services/leagues"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var _ leagues.ILeagueService = (*IIHFService)(nil)

// fakeClient serves hand-made fixtures; games is a queue of game answers.
type fakeClient struct {
	mu          sync.Mutex
	schedule    client.Schedule
	scheduleErr error
	tournament  client.Tournament
	tournErr    error
	games       []gameAnswer
	lastGame    gameAnswer
	ttl         time.Duration
}

type gameAnswer struct {
	game client.Game
	err  error
}

func (f *fakeClient) GetSchedule(int) (client.Schedule, error) {
	return f.schedule, f.scheduleErr
}

func (f *fakeClient) GetTournament(int) (client.Tournament, error) {
	return f.tournament, f.tournErr
}

func (f *fakeClient) GetGame(int, int) (client.Game, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.games) > 0 {
		f.lastGame, f.games = f.games[0], f.games[1:]
	}
	return f.lastGame.game, f.lastGame.err
}

func (f *fakeClient) SetScheduleTTL(d time.Duration) { f.ttl = d }

func mustRead(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	require.NoError(t, err)
	return b
}

func newFake(t *testing.T) *fakeClient {
	sched, err := client.DecodeSchedule(mustRead(t, "schedule.json"))
	require.NoError(t, err)
	tour, err := client.DecodeTournament(mustRead(t, "tournament.json"))
	require.NoError(t, err)
	return &fakeClient{schedule: sched, tournament: tour}
}

var fixedNow = time.Date(2026, 12, 26, 23, 30, 0, 0, time.UTC)

func newService(f *fakeClient) *IIHFService {
	return &IIHFService{Client: f, TournamentIDs: []int{781}, Now: func() time.Time { return fixedNow }}
}

func gameDoc(t *testing.T, js string) client.Game {
	t.Helper()
	g, err := client.DecodeGame([]byte(js))
	require.NoError(t, err)
	return g
}

func live(home, away int) string {
	return `{"tournamentId":781,"number":3,"homeTeamCode":"CAN","guestTeamCode":"SUI","state":{"status":"inPlay","statusText":"1st Period","homeScore":` +
		itoa(home) + `,"guestScore":` + itoa(away) + `,"overtime":false,"shootout":false}}`
}

func itoa(n int) string { return strconv.Itoa(n) }

func activeGame(t *testing.T, s *IIHFService) models.Game {
	ch := make(chan []models.Game)
	go s.GetActiveGames(ch)
	games := <-ch
	require.Len(t, games, 1)
	return games[0]
}

// step runs one poll as main.checkGame does and returns the events.
func step(s *IIHFService, g *models.Game) []models.Event {
	uch := make(chan models.GameUpdate)
	go s.GetGameUpdate(*g, uch)
	u := <-uch
	ech := make(chan []models.Event)
	go s.GetEvents(u, ech)
	ev := <-ech
	g.CurrentState = u.NewState
	return ev
}

func TestMapStatus(t *testing.T) {
	for in, want := range map[string]models.GameStatus{
		"scheduled": models.StatusUpcoming, "inPlay": models.StatusActive, "INPLAY": models.StatusActive,
		"completed": models.StatusEnded,
	} {
		got, ok := mapStatus(in)
		assert.True(t, ok, in)
		assert.Equal(t, want, got, in)
	}
	got, ok := mapStatus("postponedMaybe")
	assert.False(t, ok)
	assert.NotEqual(t, models.StatusActive, got, "unknown must never be live")
}

func TestIsRealTeam(t *testing.T) {
	known := map[string]string{"CAN": "Canada"}
	assert.True(t, isRealTeam("CAN", known))
	assert.False(t, isRealTeam("USA", known), "team list is the authority when known")
	for _, c := range []string{"QF", "SF", "A5", "B5", "LSF", "WSF", "TBD", "", "can"} {
		assert.False(t, isRealTeam(c, nil), c)
	}
	assert.True(t, isRealTeam("USA", nil))
}

func TestParseTournamentIDs(t *testing.T) {
	assert.Equal(t, []int{781}, parseTournamentIDs(nil))
	assert.Equal(t, []int{781}, parseTournamentIDs([]string{"abc", "-3"}))
	assert.Equal(t, []int{781, 790}, parseTournamentIDs([]string{"781,790", "781"}))
	assert.Equal(t, []int{12, 13}, parseTournamentIDs([]string{"12 13"}))
}

func TestGameCode(t *testing.T) {
	tid, n, err := parseGameCode(GameCode(781, 3))
	require.NoError(t, err)
	assert.Equal(t, 781, tid)
	assert.Equal(t, 3, n)
	_, _, err = parseGameCode("9193")
	assert.Error(t, err)
}

func TestScoreDecoding(t *testing.T) {
	g := gameDoc(t, `{"number":3,"state":{"status":"inPlay","homeScore":"2","guestScore":null}}`)
	assert.Equal(t, client.Score{Value: 2, Valid: true}, g.State.HomeScore)
	assert.False(t, g.State.GuestScore.Valid)
	g = gameDoc(t, `{"number":3,"state":{"status":"inPlay","homeScore":"x","guestScore":-1}}`)
	assert.False(t, g.State.HomeScore.Valid)
	assert.False(t, g.State.GuestScore.Valid)
	_, err := client.DecodeGame([]byte(`<html>busy</html>`))
	assert.Error(t, err)
	_, err = client.DecodeGame([]byte(`{}`))
	assert.Error(t, err)
}

func TestGetActiveGames(t *testing.T) {
	f := newFake(t)
	s := newService(f)
	g := activeGame(t, s) // QF v QF is inPlay but skipped; unknown status is not live
	assert.Equal(t, "781-3", g.GameCode)
	assert.Equal(t, models.League(models.LeagueIdIIHF), g.LeagueId)
	assert.Equal(t, "CAN", g.CurrentState.Home.Team.TeamCode)
	assert.Equal(t, "Canada", g.CurrentState.Home.Team.TeamName)
	assert.Equal(t, "SUI", g.CurrentState.Away.Team.TeamCode)
	assert.Equal(t, 2, g.CurrentState.Home.Score)
	assert.Equal(t, models.GameStatus(models.StatusActive), g.CurrentState.Status)
	assert.Equal(t, time.Date(2026, 12, 26, 23, 0, 0, 0, time.UTC), g.GameDetails.GameDate.UTC())
	assert.Equal(t, hotScheduleTTL, f.ttl, "live game: schedule reused for 1 min only")
}

func TestGetActiveGames_ScheduleError(t *testing.T) {
	f := newFake(t)
	f.scheduleErr = errors.New("down")
	ch := make(chan []models.Game)
	go newService(f).GetActiveGames(ch)
	assert.Empty(t, <-ch)
}

func TestGetUpcomingGames_Placeholders(t *testing.T) {
	s := newService(newFake(t))
	ch := make(chan []models.Game)
	go s.GetUpcomingGames(ch)
	games := <-ch
	codes := map[string]models.Game{}
	for _, g := range games {
		codes[g.GameCode] = g
	}
	assert.Contains(t, codes, "781-4")
	assert.Contains(t, codes, "781-21")
	assert.Contains(t, codes, "781-28")
	assert.NotContains(t, codes, "781-1")
	assert.Equal(t, "TBD (LSF)", codes["781-28"].CurrentState.Home.Team.TeamName)
	assert.Equal(t, "TBD (A5)", codes["781-21"].CurrentState.Home.Team.TeamName)
}

func TestGetGamesByDate(t *testing.T) {
	s := newService(newFake(t))
	ch := make(chan []models.Game)
	go s.GetGamesByDate("2027-01-05", ch)
	games := <-ch
	require.NotEmpty(t, games)
	for _, g := range games {
		assert.Equal(t, "2027-01-05", g.GameDetails.GameDate.Local().Format("2006-01-02"))
	}
}

func TestTeams(t *testing.T) {
	f := newFake(t)
	teams := newService(f).Teams()
	assert.Len(t, teams, 10)
	for _, tm := range teams {
		assert.True(t, isRealTeam(tm.Code, nil), tm.Code)
	}
	f.tournErr = errors.New("down")
	teams = (&IIHFService{Client: f}).Teams()
	assert.Len(t, teams, len(fallbackTeams), "fallback list when the tournament cannot be read")
}

func TestStaleTournamentWarnsOnce(t *testing.T) {
	f := newFake(t)
	s := newService(f)
	s.Now = func() time.Time { return time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC) }
	s.Teams()
	s.Teams()
	assert.True(t, s.warned[781])
}

func TestSeedOnFirstSight_NoBurst(t *testing.T) {
	f := newFake(t)
	s := newService(f)
	g := activeGame(t, s) // 2-1 on the board when we start
	f.games = []gameAnswer{{game: gameDoc(t, live(2, 1))}, {game: gameDoc(t, live(3, 1))}}
	assert.Empty(t, step(s, &g), "goals already scored are not news")
	ev := step(s, &g)
	require.Len(t, ev, 1)
	assert.Equal(t, "CAN", ev[0].TeamCode)
	assert.Equal(t, "SUI", ev[0].OpponentCode)
	assert.Equal(t, models.LeagueIdIIHF, ev[0].LeagueId)
	assert.Equal(t, "IIHF", ev[0].LeagueName)
}

func TestSeedOnFirstSight_UsesHigherOfScheduleAndDetail(t *testing.T) {
	f := newFake(t)
	s := newService(f)
	g := activeGame(t, s) // schedule (maybe stale) says 2-1
	f.games = []gameAnswer{{game: gameDoc(t, live(3, 1))}}
	assert.Empty(t, step(s, &g))
}

func TestTwoGoalsInOnePoll(t *testing.T) {
	f := newFake(t)
	s := newService(f)
	g := activeGame(t, s)
	f.games = []gameAnswer{{game: gameDoc(t, live(2, 1))}, {game: gameDoc(t, live(4, 2))}}
	step(s, &g)
	ev := step(s, &g)
	require.Len(t, ev, 3)
	assert.Equal(t, []string{"CAN", "CAN", "SUI"}, []string{ev[0].TeamCode, ev[1].TeamCode, ev[2].TeamCode})
}

func TestErrorAndNotFoundChangeNothing(t *testing.T) {
	f := newFake(t)
	s := newService(f)
	g := activeGame(t, s)
	f.games = []gameAnswer{
		{game: gameDoc(t, live(2, 1))},
		{err: errors.New("timeout")},
		{err: client.ErrNotFound},
		{err: client.ErrBackoff},
		{game: gameDoc(t, live(3, 1))},
	}
	step(s, &g)
	for i := 0; i < 3; i++ {
		before := g.CurrentState
		assert.Empty(t, step(s, &g))
		assert.Equal(t, before, g.CurrentState, "an error must leave the state exactly as it was")
	}
	assert.Len(t, step(s, &g), 1, "the next good answer fires only the new goal")
}

func TestDecreaseAndReturnDoNotFire(t *testing.T) {
	f := newFake(t)
	s := newService(f)
	g := activeGame(t, s)
	f.games = []gameAnswer{
		{game: gameDoc(t, live(2, 1))},
		{game: gameDoc(t, live(3, 1))}, // goal
		{game: gameDoc(t, live(2, 1))}, // taken back, or a stale copy
		{game: gameDoc(t, live(3, 1))}, // back to a counted score
		{game: gameDoc(t, live(4, 1))}, // a real new goal
	}
	step(s, &g)
	assert.Len(t, step(s, &g), 1)
	assert.Empty(t, step(s, &g))
	assert.Equal(t, 2, g.CurrentState.Home.Score, "the board shows the lower score")
	assert.Empty(t, step(s, &g))
	assert.Len(t, step(s, &g), 1)
}

func TestStatusNeverGoesBackAndUnknownKeeps(t *testing.T) {
	f := newFake(t)
	s := newService(f)
	g := activeGame(t, s)
	f.games = []gameAnswer{
		{game: gameDoc(t, `{"number":3,"homeTeamCode":"CAN","guestTeamCode":"SUI","state":{"status":"scheduled","homeScore":2,"guestScore":1}}`)},
		{game: gameDoc(t, `{"number":3,"homeTeamCode":"CAN","guestTeamCode":"SUI","state":{"status":"weird","homeScore":2,"guestScore":1}}`)},
		{game: gameDoc(t, `{"number":3,"homeTeamCode":"CAN","guestTeamCode":"SUI","state":{"status":"completed","statusText":"Final","homeScore":2,"guestScore":1}}`)},
		{game: gameDoc(t, `{"number":3,"homeTeamCode":"CAN","guestTeamCode":"SUI","state":{"status":"inPlay","homeScore":2,"guestScore":1}}`)},
	}
	step(s, &g)
	assert.Equal(t, models.GameStatus(models.StatusActive), g.CurrentState.Status)
	step(s, &g)
	assert.Equal(t, models.GameStatus(models.StatusActive), g.CurrentState.Status)
	step(s, &g)
	assert.Equal(t, models.GameStatus(models.StatusEnded), g.CurrentState.Status)
	assert.Equal(t, "Final", g.CurrentState.Clock)
	step(s, &g)
	assert.Equal(t, models.GameStatus(models.StatusEnded), g.CurrentState.Status)
}

func TestOvertimeWinnerFiresEvenWithFinal(t *testing.T) {
	f := newFake(t)
	s := newService(f)
	g := activeGame(t, s)
	f.games = []gameAnswer{
		{game: gameDoc(t, live(2, 1))},
		{game: gameDoc(t, `{"number":3,"homeTeamCode":"CAN","guestTeamCode":"SUI","state":{"status":"inPlay","homeScore":2,"guestScore":2,"overtime":true}}`)},
		{game: gameDoc(t, `{"number":3,"homeTeamCode":"CAN","guestTeamCode":"SUI","state":{"status":"completed","homeScore":3,"guestScore":2,"overtime":true}}`)},
	}
	step(s, &g)
	assert.Len(t, step(s, &g), 1)
	ev := step(s, &g)
	require.Len(t, ev, 1)
	assert.Equal(t, "CAN", ev[0].TeamCode)
	assert.Equal(t, "OVERTIME", g.CurrentState.PeriodType)
	assert.Equal(t, models.GameStatus(models.StatusEnded), g.CurrentState.Status)
}

func TestShootoutGoalsNotAnnounced(t *testing.T) {
	f := newFake(t)
	s := newService(f)
	g := activeGame(t, s)
	f.games = []gameAnswer{
		{game: gameDoc(t, live(2, 1))},
		{game: gameDoc(t, `{"number":3,"homeTeamCode":"CAN","guestTeamCode":"SUI","state":{"status":"inPlay","homeScore":2,"guestScore":2,"overtime":true,"shootout":true}}`)},
		{game: gameDoc(t, `{"number":3,"homeTeamCode":"CAN","guestTeamCode":"SUI","state":{"status":"completed","homeScore":2,"guestScore":3,"overtime":true,"shootout":true}}`)},
		// a later copy without the flag must not fire the shootout goal either
		{game: gameDoc(t, `{"number":3,"homeTeamCode":"CAN","guestTeamCode":"SUI","state":{"status":"completed","homeScore":2,"guestScore":3,"overtime":true}}`)},
	}
	step(s, &g)
	assert.Empty(t, step(s, &g), "the shootout flag arrives with the score tied: nothing fires")
	assert.Empty(t, step(s, &g))
	assert.Equal(t, 3, g.CurrentState.Away.Score, "final score still shown")
	assert.Equal(t, "SHOOTOUT", g.CurrentState.PeriodType)
	assert.Empty(t, step(s, &g))
}

func TestPlaceholderReplacedByRealTeam(t *testing.T) {
	f := newFake(t)
	s := newService(f)
	g := gameFromSchedule(781, f.schedule.Games[5], nil, fixedNow) // QF v QF
	g.CurrentState.Status = models.StatusActive
	f.games = []gameAnswer{{game: gameDoc(t, `{"number":22,"homeTeamCode":"FIN","guestTeamCode":"LAT","state":{"status":"inPlay","homeScore":0,"guestScore":0}}`)}}
	g.GameCode = "781-22"
	step(s, &g)
	assert.Equal(t, "FIN", g.CurrentState.Home.Team.TeamCode)
	assert.Equal(t, "Finland", g.CurrentState.Home.Team.TeamName)
	assert.Equal(t, "LAT", g.CurrentState.Away.Team.TeamCode)
}

func TestBadGameCodeChangesNothing(t *testing.T) {
	s := newService(newFake(t))
	g := models.Game{GameCode: "9193", LeagueId: models.LeagueIdIIHF}
	assert.Empty(t, step(s, &g))
}

// Concurrent polls of one game (main.go starts one checkGame per second)
// must not announce the same goal twice.
func TestConcurrentPollsFireOnce(t *testing.T) {
	f := newFake(t)
	s := newService(f)
	g := activeGame(t, s)
	f.games = []gameAnswer{{game: gameDoc(t, live(2, 1))}}
	step(s, &g)
	f.games = []gameAnswer{{game: gameDoc(t, live(3, 1))}}
	var wg sync.WaitGroup
	var mu sync.Mutex
	total := 0
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(local models.Game) {
			defer wg.Done()
			n := len(step(s, &local))
			mu.Lock()
			total += n
			mu.Unlock()
		}(g)
	}
	wg.Wait()
	assert.Equal(t, 1, total)
}

func TestScheduleTTLFor(t *testing.T) {
	now := fixedNow
	at := func(d time.Duration) string { return now.Add(d).Format(time.RFC3339) }
	cases := []struct {
		status string
		start  string
		want   time.Duration
	}{
		{"inPlay", at(-time.Hour), hotScheduleTTL},
		{"completed", at(-time.Hour), coldScheduleTTL},
		{"scheduled", at(10 * time.Minute), hotScheduleTTL},
		{"scheduled", at(-10 * time.Minute), hotScheduleTTL}, // late, waiting for inPlay
		{"scheduled", at(20*time.Minute + time.Second), 5*time.Minute + time.Second},
		{"scheduled", at(22 * time.Minute), 7 * time.Minute},
		{"scheduled", at(5 * time.Hour), coldScheduleTTL},
		{"scheduled", at(-5 * time.Hour), coldScheduleTTL},
		{"scheduled", "bad", coldScheduleTTL},
	}
	for _, c := range cases {
		assert.Equal(t, c.want, scheduleTTLFor(client.ScheduleGame{Status: c.status, DateTime: c.start}, now), c.status+" "+c.start)
	}
}

// TestReplay drives a hand-made poll sequence (testdata/replay_game3.jsonl,
// same shape as the live feed) through the service and checks the goals.
func TestReplay(t *testing.T) {
	f := newFake(t)
	s := newService(f)
	g := activeGame(t, s)
	file, err := os.Open("testdata/replay_game3.jsonl")
	require.NoError(t, err)
	defer func() { _ = file.Close() }()
	sc := bufio.NewScanner(file)
	var goals []string
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		if line == "ERROR" {
			f.games = []gameAnswer{{err: errors.New("replayed failure")}}
		} else {
			f.games = []gameAnswer{{game: gameDoc(t, line)}}
		}
		for _, e := range step(s, &g) {
			goals = append(goals, e.TeamCode)
		}
	}
	require.NoError(t, sc.Err())
	assert.Equal(t, []string{"CAN", "SUI", "SUI", "SUI", "CAN"}, goals)
	assert.Equal(t, models.GameStatus(models.StatusEnded), g.CurrentState.Status)
	assert.Equal(t, 5, g.CurrentState.Home.Score)
	assert.Equal(t, 4, g.CurrentState.Away.Score)
	assert.Equal(t, "SHOOTOUT", g.CurrentState.PeriodType)
}

func TestOlderSequenceIsIgnored(t *testing.T) {
	f := newFake(t)
	s := newService(f)
	g := activeGame(t, s)
	doc := func(h, a, seq int) string {
		return `{"number":3,"homeTeamCode":"CAN","guestTeamCode":"SUI","state":{"status":"inPlay","statusText":"Period 2","homeScore":` +
			itoa(h) + `,"guestScore":` + itoa(a) + `,"sequence":` + itoa(seq) + `}}`
	}
	f.games = []gameAnswer{
		{game: gameDoc(t, doc(2, 1, 100))},
		{game: gameDoc(t, doc(3, 1, 120))}, // goal
		{game: gameDoc(t, doc(2, 1, 110))}, // older copy: ignored, board unchanged
		{game: gameDoc(t, doc(2, 1, 130))}, // newer and lower: a goal taken back
	}
	step(s, &g)
	assert.Len(t, step(s, &g), 1)
	assert.Empty(t, step(s, &g))
	assert.Equal(t, 3, g.CurrentState.Home.Score, "stale copy does not touch the board")
	assert.Empty(t, step(s, &g))
	assert.Equal(t, 2, g.CurrentState.Home.Score)
}
