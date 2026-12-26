package iihf

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// Wire formats of the IIHF game-center API
// (https://game-center-api.iihf.com/game-center/...). The API is undocumented;
// these structs only name the fields GoalFeed reads, so new upstream fields
// are ignored rather than breaking the decode.

// Score is a goal count that decodes from a JSON number, a quoted number
// ("2", as the retired realtime.iihf.com feed sent) or null. Valid is false
// when the value was null, missing or not a number, so a blank or broken
// score is never mistaken for 0.
type Score struct {
	Value int
	Valid bool
}

// UnmarshalJSON implements json.Unmarshaler.
func (s *Score) UnmarshalJSON(data []byte) error {
	*s = Score{}
	data = bytes.TrimSpace(data)
	if len(data) == 0 || bytes.Equal(data, []byte("null")) {
		return nil
	}
	raw := string(data)
	if data[0] == '"' {
		var str string
		if err := json.Unmarshal(data, &str); err != nil {
			return nil
		}
		raw = strings.TrimSpace(str)
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		// Not a usable score: leave it invalid instead of failing the whole
		// document, so one odd field cannot hide every other game.
		return nil
	}
	s.Value, s.Valid = n, true
	return nil
}

// MarshalJSON writes the score back as a number, or null when invalid.
func (s Score) MarshalJSON() ([]byte, error) {
	if !s.Valid {
		return []byte("null"), nil
	}
	return []byte(strconv.Itoa(s.Value)), nil
}

// ScheduleGame is one entry of /tournaments/{id}/schedule.
type ScheduleGame struct {
	Number          int    `json:"number"`
	DateTime        string `json:"dateTime"` // RFC 3339 with the venue's offset
	DateToBeDecided bool   `json:"dateToBeDecided"`
	Stage           string `json:"stage"`
	Group           string `json:"group"`
	Venue           string `json:"venue"`
	HomeTeamCode    string `json:"homeTeamCode"`
	GuestTeamCode   string `json:"guestTeamCode"`
	Status          string `json:"status"` // scheduled | inPlay | completed
	StatusText      string `json:"statusText"`
	HomeScore       Score  `json:"homeScore"`
	GuestScore      Score  `json:"guestScore"`
	Overtime        bool   `json:"overtime"`
	Shootout        bool   `json:"shootout"`
}

// Schedule is /tournaments/{id}/schedule.
type Schedule struct {
	TournamentID int            `json:"tournamentId"`
	Phase        string         `json:"phase"`
	Games        []ScheduleGame `json:"games"`
}

// GameState is the "state" object of /tournaments/{id}/games/{n}.
type GameState struct {
	Status     string `json:"status"`
	StatusText string `json:"statusText"`
	HomeScore  Score  `json:"homeScore"`
	GuestScore Score  `json:"guestScore"`
	Overtime   bool   `json:"overtime"`
	Shootout   bool   `json:"shootout"`
	// Sequence is the id of the latest play-by-play event; it only grows
	// during a game, so a lower value marks an older (stale) copy.
	Sequence Score `json:"sequence"`
}

// Game is /tournaments/{id}/games/{n}.
type Game struct {
	TournamentID    int       `json:"tournamentId"`
	Number          int       `json:"number"`
	DateTime        string    `json:"dateTime"`
	DateToBeDecided bool      `json:"dateToBeDecided"`
	Stage           string    `json:"stage"`
	Group           string    `json:"group"`
	Venue           string    `json:"venue"`
	HomeTeamCode    string    `json:"homeTeamCode"`
	GuestTeamCode   string    `json:"guestTeamCode"`
	State           GameState `json:"state"`
}

// Team is one entry of the "teams" list of /tournaments/{id}.
type Team struct {
	Code  string `json:"code"`
	Name  string `json:"name"`
	Group string `json:"group"`
}

// Tournament is /tournaments/{id}.
type Tournament struct {
	ID        int    `json:"id"`
	Title     string `json:"title"`
	StartDate string `json:"startDate"` // YYYY-MM-DD
	EndDate   string `json:"endDate"`   // YYYY-MM-DD
	Phase     string `json:"phase"`
	Teams     []Team `json:"teams"`
}

// DecodeSchedule, DecodeGame and DecodeTournament parse a response body and
// fail on bodies that are not the expected document (an HTML error page, an
// empty object), so callers can tell a bad answer from a real one.
func DecodeSchedule(body []byte) (Schedule, error) {
	var s Schedule
	if err := json.Unmarshal(body, &s); err != nil {
		return Schedule{}, fmt.Errorf("iihf schedule: %w", err)
	}
	if s.TournamentID == 0 && len(s.Games) == 0 {
		return Schedule{}, fmt.Errorf("iihf schedule: empty document")
	}
	return s, nil
}

func DecodeGame(body []byte) (Game, error) {
	var g Game
	if err := json.Unmarshal(body, &g); err != nil {
		return Game{}, fmt.Errorf("iihf game: %w", err)
	}
	if g.Number == 0 || g.State.Status == "" {
		return Game{}, fmt.Errorf("iihf game: missing number or state")
	}
	return g, nil
}

func DecodeTournament(body []byte) (Tournament, error) {
	var t Tournament
	if err := json.Unmarshal(body, &t); err != nil {
		return Tournament{}, fmt.Errorf("iihf tournament: %w", err)
	}
	if t.ID == 0 {
		return Tournament{}, fmt.Errorf("iihf tournament: missing id")
	}
	return t, nil
}
