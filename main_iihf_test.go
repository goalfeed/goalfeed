package main

import (
	"goalfeed/config"
	"sync"
	"testing"
	"time"

	iihfClients "goalfeed/clients/leagues/iihf"
	"goalfeed/models"
	"goalfeed/services/leagues/iihf"
	"goalfeed/targets/memoryStore"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// iihfFake serves one schedule and the latest game document.
type iihfFake struct {
	mu   sync.Mutex
	game iihfClients.Game
	err  error
}

func (f *iihfFake) GetSchedule(int) (iihfClients.Schedule, error) {
	return iihfClients.DecodeSchedule([]byte(`{"tournamentId":781,"games":[
{"number":3,"dateTime":"2026-12-26T17:00:00-06:00","homeTeamCode":"CAN","guestTeamCode":"SUI","status":"inPlay","homeScore":1,"guestScore":0},
{"number":22,"dateTime":"2027-01-02T12:00:00-06:00","homeTeamCode":"QF","guestTeamCode":"QF","status":"inPlay","homeScore":0,"guestScore":0}]}`))
}

func (f *iihfFake) GetTournament(int) (iihfClients.Tournament, error) {
	return iihfClients.DecodeTournament([]byte(`{"id":781,"endDate":"2099-01-05","teams":[{"code":"CAN","name":"Canada"},{"code":"SUI","name":"Switzerland"}]}`))
}

func (f *iihfFake) GetGame(int, int) (iihfClients.Game, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.game, f.err
}

func (f *iihfFake) set(t *testing.T, body string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
	if body != "" {
		g, decErr := iihfClients.DecodeGame([]byte(body))
		require.NoError(t, decErr)
		f.game = g
	}
}

func TestLeagueNameToWatchConfigKey_IIHF(t *testing.T) {
	assert.Equal(t, "iihf", leagueNameToWatchConfigKey("IIHF"))
}

// TestIIHF_EndToEnd runs the real IIHF service through main's discovery and
// checkGame path: one Home Assistant goal event per goal, nothing for the
// score on the board at start, nothing on an error or a taken-back goal,
// and the game leaves monitoring when final.
func TestIIHF_EndToEnd(t *testing.T) {
	setupTest(t)
	config.Set("watch.iihf", []string{"CAN"})
	defer config.Set("watch.iihf", nil)

	var mu sync.Mutex
	var sent []models.Event
	oldSender, oldCustom, oldPub, oldEnd := eventSender, customEventSender, teamSensorPublisher, endOfGamePublisher
	eventSender = func(e models.Event) { mu.Lock(); sent = append(sent, e); mu.Unlock() }
	customEventSender = func(string, map[string]interface{}) {}
	teamSensorPublisher = func(models.Game) {}
	endOfGamePublisher = func(models.Game) {}
	defer func() {
		waitBackground(t)
		eventSender, customEventSender, teamSensorPublisher, endOfGamePublisher = oldSender, oldCustom, oldPub, oldEnd
	}()

	fake := &iihfFake{}
	svc := &iihf.IIHFService{Client: fake, TournamentIDs: []int{781}}
	leagueServices[models.LeagueIdIIHF] = svc

	checkForNewActiveGames(svc)
	key := "4-781-3"
	require.Contains(t, memoryStore.GetActiveGameKeys(), key, "CAN v SUI is watched")
	assert.NotContains(t, memoryStore.GetActiveGameKeys(), "4-781-22", "QF v QF is never watched")

	count := func() int { mu.Lock(); defer mu.Unlock(); return len(sent) }
	poll := func(body string, err error) {
		fake.set(t, body, err)
		checkGame(key)
		time.Sleep(50 * time.Millisecond) // events are sent from goroutines
	}
	doc := func(status string, h, a int) string {
		return `{"number":3,"homeTeamCode":"CAN","guestTeamCode":"SUI","state":{"status":"` + status + `","homeScore":` +
			string(rune('0'+h)) + `,"guestScore":` + string(rune('0'+a)) + `}}`
	}

	poll(doc("inPlay", 1, 0), nil) // first sight: 1-0 already on the board
	assert.Equal(t, 0, count())
	poll(doc("inPlay", 2, 0), nil) // CAN goal
	assert.Equal(t, 1, count())
	poll("", assert.AnError) // failed fetch
	assert.Equal(t, 1, count())
	poll(doc("inPlay", 2, 1), nil) // SUI goal: not watched, not sent
	assert.Equal(t, 1, count())
	poll(doc("inPlay", 1, 1), nil) // taken back
	poll(doc("inPlay", 2, 1), nil) // back again: no repeat
	assert.Equal(t, 1, count())
	poll(doc("completed", 3, 1), nil) // CAN goal and final
	assert.Equal(t, 2, count())

	mu.Lock()
	for _, e := range sent {
		assert.Equal(t, "CAN", e.TeamCode)
		assert.Equal(t, "SUI", e.OpponentCode)
		assert.Equal(t, models.LeagueIdIIHF, e.LeagueId)
	}
	mu.Unlock()
	assert.NotContains(t, memoryStore.GetActiveGameKeys(), key, "final game leaves monitoring")
}
