package iihf

import (
	"errors"
	"os"
	"path/filepath"
	"sort"
	"testing"

	client "goalfeed/clients/leagues/iihf"
	"goalfeed/models"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestReplayRecordingDir replays a recording made outside the repo: a
// directory of HHMMSS-game.json bodies of /tournaments/{id}/games/{n}, in
// name order, one per poll. It is skipped unless IIHF_REPLAY_DIR is set:
//
//	IIHF_REPLAY_DIR=/path/to/g1 go test -run TestReplayRecordingDir -v ./services/leagues/iihf
//
// The game is picked up at the first "inPlay" body, as the poller would.
// Every score change is logged next to the goal events fired, and the test
// fails unless each team's events equal its highest score reached outside a
// shootout minus the score at pick-up. Recordings are not committed.
func TestReplayRecordingDir(t *testing.T) {
	dir := os.Getenv("IIHF_REPLAY_DIR")
	if dir == "" {
		t.Skip("IIHF_REPLAY_DIR not set")
	}
	files, err := filepath.Glob(filepath.Join(dir, "*-game.json"))
	require.NoError(t, err)
	require.NotEmpty(t, files, "no *-game.json in %s", dir)
	sort.Strings(files)

	f := &fakeClient{tournErr: errors.New("names not needed")}
	s := &IIHFService{Client: f}
	var g *models.Game
	var seedH, seedA, maxH, maxA, lastH, lastA int
	fired := map[string]int{}
	for _, path := range files {
		body, err := os.ReadFile(path)
		require.NoError(t, err)
		doc, err := client.DecodeGame(body)
		if err != nil {
			t.Logf("%s: unreadable (%v), replayed as a failed fetch", filepath.Base(path), err)
			f.games = []gameAnswer{{err: err}}
		} else {
			f.games = []gameAnswer{{game: doc}}
		}
		if g == nil {
			if err != nil || doc.State.Status != "inPlay" {
				t.Logf("%s: %s, not live yet", filepath.Base(path), doc.State.Status)
				continue
			}
			seedH, seedA = doc.State.HomeScore.Value, doc.State.GuestScore.Value
			maxH, maxA, lastH, lastA = seedH, seedA, seedH, seedA
			g = &models.Game{
				GameCode: GameCode(doc.TournamentID, doc.Number),
				LeagueId: models.LeagueIdIIHF,
				CurrentState: models.GameState{
					Home:   models.TeamState{Team: makeTeam(doc.HomeTeamCode, nil), Score: seedH},
					Away:   models.TeamState{Team: makeTeam(doc.GuestTeamCode, nil), Score: seedA},
					Status: models.StatusActive,
				},
			}
			t.Logf("%s: picked up live at %d-%d (%s)", filepath.Base(path), seedH, seedA, doc.State.StatusText)
		}
		events := step(s, g)
		for _, e := range events {
			fired[e.TeamCode]++
		}
		if err == nil {
			h, a := doc.State.HomeScore.Value, doc.State.GuestScore.Value
			if !doc.State.Shootout {
				maxH, maxA = max(maxH, h), max(maxA, a)
			}
			if h != lastH || a != lastA || len(events) > 0 {
				t.Logf("%s: %s %d-%d %s  status=%s %q  events=%d", filepath.Base(path), doc.HomeTeamCode, h, a, doc.GuestTeamCode, doc.State.Status, doc.State.StatusText, len(events))
			}
			lastH, lastA = h, a
		}
	}
	require.NotNil(t, g, "the recording never shows the game live")
	t.Logf("final: %s %d-%d %s status=%v periodType=%s; goals fired: %v",
		g.CurrentState.Home.Team.TeamCode, g.CurrentState.Home.Score, g.CurrentState.Away.Score,
		g.CurrentState.Away.Team.TeamCode, g.CurrentState.Status, g.CurrentState.PeriodType, fired)
	assert.Equal(t, maxH-seedH, fired[g.CurrentState.Home.Team.TeamCode], "home goals")
	assert.Equal(t, maxA-seedA, fired[g.CurrentState.Away.Team.TeamCode], "away goals")
}
