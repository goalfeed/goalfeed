// Package iihf follows IIHF tournaments (World Juniors, Worlds) through the
// public IIHF game-center API.
//
// Tournament selection: the API has no public "current tournament" listing
// (/tournaments answers 401), so the tournaments to follow are a setting,
// iihf.tournament_ids (env GOALFEED_IIHF_TOURNAMENT_IDS, space or comma
// separated), defaulting to DefaultTournamentIDs. Each tournament's dates are
// read from /tournaments/{id}; once a configured tournament has ended a
// warning is logged once so a stale id is visible instead of silently quiet.
//
// Goal rules (see GetGameUpdate):
//   - Seed on first sight: the first update of a game records the score
//     already on the board and fires nothing, so starting mid-game is quiet.
//   - Per team, a "counted" high-water mark: a goal fires only when the score
//     goes above every score already counted. A failed, stale or error
//     answer changes nothing; a decrease (goal taken back, or an older CDN
//     copy) fires nothing, and the score coming back to a value already
//     counted fires nothing again. The cost: if a goal is taken back and a
//     different goal later brings the team back to the same score, that
//     second goal is not announced. A stale copy flipping 2-1-2 is far more
//     likely than that, and a false goal light is the worse failure.
//   - The game document carries a "sequence" (latest play id) that only
//     grows; an answer with a lower sequence than one already seen is an
//     older CDN copy and is ignored completely.
//   - Shootout: while the feed flags the game as a shootout, score changes
//     are counted but no goal event fires. The deciding shootout goal is
//     added to the final score by the IIHF, but it is not a goal scored in
//     play; the final score and status still reach the sensors.
//   - Status never moves backwards (upcoming < live < final), and an
//     unknown status keeps the previous one; nothing unknown counts as live.
package iihf

import (
	"fmt"
	"goalfeed/clients/leagues/iihf"
	"goalfeed/config"
	"goalfeed/models"
	"goalfeed/utils"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DefaultTournamentIDs is used when iihf.tournament_ids is not set:
// 781 = IIHF World Junior Championship 2027 (2026-12-26 to 2027-01-05).
var DefaultTournamentIDs = []int{781}

// ConfigKeyTournamentIDs is the setting that lists the tournaments to follow.
const ConfigKeyTournamentIDs = "iihf.tournament_ids"

const (
	hotScheduleTTL  = time.Minute
	coldScheduleTTL = 10 * time.Minute
)

var logger = utils.GetLogger()

type goalMark struct{ home, away, sequence int }

// IIHFService implements leagues.ILeagueService for IIHF tournaments. Use a
// pointer: it holds the per-game goal marks and must be shared (see Default).
type IIHFService struct {
	Client        iihf.IIIHFApiClient
	TournamentIDs []int
	Now           func() time.Time

	mu     sync.Mutex
	marks  map[string]goalMark // GameCode -> scores already counted
	teams  map[int]map[string]string
	warned map[int]bool
}

var (
	defaultOnce    sync.Once
	defaultService *IIHFService
)

// Default returns the process-wide IIHF service, so the poller and the web
// API share one HTTP cache and one set of goal marks.
func Default() *IIHFService {
	defaultOnce.Do(func() {
		defaultService = &IIHFService{
			Client:        iihf.NewClient(),
			TournamentIDs: TournamentIDsFromConfig(),
		}
	})
	return defaultService
}

// TournamentIDsFromConfig reads iihf.tournament_ids, falling back to
// DefaultTournamentIDs when it is unset or holds no valid id.
func TournamentIDsFromConfig() []int {
	return parseTournamentIDs(config.GetStringSlice(ConfigKeyTournamentIDs))
}

func parseTournamentIDs(raw []string) []int {
	var ids []int
	seen := map[int]bool{}
	for _, item := range raw {
		for _, f := range strings.FieldsFunc(item, func(r rune) bool { return r == ',' || r == ' ' || r == ';' }) {
			n, err := strconv.Atoi(strings.TrimSpace(f))
			if err != nil || n <= 0 || seen[n] {
				continue
			}
			seen[n] = true
			ids = append(ids, n)
		}
	}
	if len(ids) == 0 {
		return append([]int(nil), DefaultTournamentIDs...)
	}
	return ids
}

func (s *IIHFService) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *IIHFService) tournamentIDs() []int {
	if len(s.TournamentIDs) == 0 {
		return DefaultTournamentIDs
	}
	return s.TournamentIDs
}

func (s *IIHFService) GetLeagueName() string {
	return "IIHF"
}

// GameCode is "<tournament>-<game number>", e.g. "781-3".
func GameCode(tournamentID, number int) string {
	return fmt.Sprintf("%d-%d", tournamentID, number)
}

func parseGameCode(code string) (tournamentID, number int, err error) {
	parts := strings.Split(code, "-")
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("iihf: bad game code %q", code)
	}
	tournamentID, err1 := strconv.Atoi(parts[0])
	number, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil {
		return 0, 0, fmt.Errorf("iihf: bad game code %q", code)
	}
	return tournamentID, number, nil
}

// mapStatus maps the feed status to a GoalFeed status. ok is false for a
// status GoalFeed does not know; callers then keep what they had.
// The live statuses come from iihf.IsLiveStatus, which the client also uses
// to refresh a live game's document every 3 to 5 s.
func mapStatus(status string) (models.GameStatus, bool) {
	if iihf.IsLiveStatus(status) {
		return models.StatusActive, true
	}
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "scheduled", "pregame", "upcoming":
		return models.StatusUpcoming, true
	case "completed", "final", "finished":
		return models.StatusEnded, true
	default:
		return models.StatusUpcoming, false
	}
}

func statusRank(s models.GameStatus) int {
	switch s {
	case models.StatusUpcoming:
		return 0
	case models.StatusActive, models.StatusDelayed:
		return 1
	case models.StatusEnded:
		return 2
	}
	return 0
}

var realTeamCode = regexp.MustCompile(`^[A-Z]{3}$`)

// placeholderCodes are three-letter codes the schedule uses for knockout
// slots: loser / winner of a semifinal, or not yet known.
var placeholderCodes = map[string]bool{"LSF": true, "WSF": true, "TBD": true, "TBA": true, "TBC": true}

// isRealTeam reports whether code names a real team rather than a knockout
// placeholder such as "QF", "SF", "A5", "LSF". When the tournament's team
// list is known it is the authority; otherwise three capital letters that
// are not a known placeholder count as a team.
func isRealTeam(code string, known map[string]string) bool {
	if len(known) > 0 {
		_, ok := known[code]
		return ok
	}
	return realTeamCode.MatchString(code) && !placeholderCodes[code]
}

// teamNames returns code -> name for a tournament, read from /tournaments/{id}
// (cached by the client for hours). It returns nil when unavailable.
func (s *IIHFService) teamNames(tournamentID int) map[string]string {
	t, err := s.Client.GetTournament(tournamentID)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.teams == nil {
		s.teams = map[int]map[string]string{}
	}
	if err != nil {
		return s.teams[tournamentID] // last known, may be nil
	}
	names := map[string]string{}
	for _, team := range t.Teams {
		if team.Code != "" {
			names[team.Code] = team.Name
		}
	}
	if len(names) > 0 {
		s.teams[tournamentID] = names
	}
	if end, err := time.Parse("2006-01-02", t.EndDate); err == nil && s.now().After(end.Add(48*time.Hour)) {
		if s.warned == nil {
			s.warned = map[int]bool{}
		}
		if !s.warned[tournamentID] {
			s.warned[tournamentID] = true
			logger.Warnf("IIHF tournament %d (%s) ended on %s; set %s to the current tournament id", tournamentID, t.Title, t.EndDate, ConfigKeyTournamentIDs)
		}
	}
	return s.teams[tournamentID]
}

func makeTeam(code string, known map[string]string) models.Team {
	name := code
	if n, ok := known[code]; ok && n != "" {
		name = n
	} else if !isRealTeam(code, known) {
		name = "TBD (" + code + ")"
	}
	return models.Team{
		TeamName: name,
		TeamCode: code,
		ExtID:    code,
		LeagueID: models.LeagueIdIIHF,
	}
}

func periodType(overtime, shootout bool) string {
	switch {
	case shootout:
		return "SHOOTOUT"
	case overtime:
		return "OVERTIME"
	default:
		return "REGULAR"
	}
}

func gameDetails(tournamentID, number int, dateTime string) models.GameDetails {
	d := models.GameDetails{GameId: GameCode(tournamentID, number), Season: strconv.Itoa(tournamentID), Timezone: "Local"}
	if t, err := time.Parse(time.RFC3339, dateTime); err == nil {
		d.GameDate = t
		d.GameTime = t.Local().Format("3:04 PM")
	}
	return d
}

func gameFromSchedule(tournamentID int, g iihf.ScheduleGame, known map[string]string, now time.Time) models.Game {
	status, _ := mapStatus(g.Status)
	return models.Game{
		GameCode:   GameCode(tournamentID, g.Number),
		LeagueId:   models.LeagueIdIIHF,
		LeagueName: "IIHF",
		CurrentState: models.GameState{
			Home:          models.TeamState{Team: makeTeam(g.HomeTeamCode, known), Score: g.HomeScore.Value},
			Away:          models.TeamState{Team: makeTeam(g.GuestTeamCode, known), Score: g.GuestScore.Value},
			Status:        status,
			FetchedAt:     now,
			PeriodType:    periodType(g.Overtime, g.Shootout),
			Clock:         g.StatusText,
			TimeRemaining: g.StatusText,
			Venue:         models.Venue{Name: g.Venue},
		},
		GameDetails: gameDetails(tournamentID, g.Number, g.DateTime),
	}
}

type scheduleEntry struct {
	tournamentID int
	game         iihf.ScheduleGame
	known        map[string]string
}

// schedule reads every configured tournament's schedule and tunes how long
// the client may reuse it: short while a game is live or due, long otherwise.
func (s *IIHFService) schedule() []scheduleEntry {
	var out []scheduleEntry
	now := s.now()
	ttl := coldScheduleTTL
	for _, tid := range s.tournamentIDs() {
		sched, err := s.Client.GetSchedule(tid)
		if err != nil {
			logger.Warnf("IIHF schedule %d unavailable: %v", tid, err)
			ttl = hotScheduleTTL // retry soon; the client's backoff still applies
			continue
		}
		known := s.teamNames(tid)
		for _, g := range sched.Games {
			out = append(out, scheduleEntry{tid, g, known})
			if d := scheduleTTLFor(g, now); d < ttl {
				ttl = d
			}
		}
	}
	if c, ok := s.Client.(interface{ SetScheduleTTL(time.Duration) }); ok {
		c.SetScheduleTTL(ttl)
	}
	return out
}

// scheduleTTLFor is how long a schedule may be reused given one game: 1 min
// while it is live or within 20 min of its start or up to 4 h past its start
// without a final; otherwise until 15 min before it starts, at most 10 min.
func scheduleTTLFor(g iihf.ScheduleGame, now time.Time) time.Duration {
	status, ok := mapStatus(g.Status)
	if ok && status == models.StatusEnded {
		return coldScheduleTTL
	}
	if ok && status == models.StatusActive {
		return hotScheduleTTL
	}
	start, err := time.Parse(time.RFC3339, g.DateTime)
	if err != nil {
		return coldScheduleTTL
	}
	until := start.Sub(now)
	if until <= 20*time.Minute && until > -4*time.Hour {
		return hotScheduleTTL
	}
	if until > 0 {
		d := until - 15*time.Minute
		if d < hotScheduleTTL {
			return hotScheduleTTL
		}
		if d < coldScheduleTTL {
			return d
		}
	}
	return coldScheduleTTL
}

// GetActiveGames returns live games between two real teams.
func (s *IIHFService) GetActiveGames(ret chan []models.Game) {
	var games []models.Game
	now := s.now()
	for _, e := range s.schedule() {
		status, ok := mapStatus(e.game.Status)
		if !ok {
			logger.Warnf("IIHF game %s has unknown status %q; not treated as live", GameCode(e.tournamentID, e.game.Number), e.game.Status)
			continue
		}
		if status != models.StatusActive {
			continue
		}
		if !isRealTeam(e.game.HomeTeamCode, e.known) || !isRealTeam(e.game.GuestTeamCode, e.known) {
			logger.Warnf("IIHF game %s is live but its teams are not known yet (%s v %s); skipped", GameCode(e.tournamentID, e.game.Number), e.game.HomeTeamCode, e.game.GuestTeamCode)
			continue
		}
		games = append(games, gameFromSchedule(e.tournamentID, e.game, e.known, now))
	}
	ret <- games
}

// GetUpcomingGames returns scheduled games, knockout placeholders included
// (shown as "TBD"; they cannot match a watched team).
func (s *IIHFService) GetUpcomingGames(ret chan []models.Game) {
	var games []models.Game
	now := s.now()
	for _, e := range s.schedule() {
		if status, ok := mapStatus(e.game.Status); ok && status == models.StatusUpcoming {
			games = append(games, gameFromSchedule(e.tournamentID, e.game, e.known, now))
		}
	}
	ret <- games
}

// GetGamesByDate returns every game whose start falls on date (YYYY-MM-DD)
// in the local time zone.
func (s *IIHFService) GetGamesByDate(date string, ret chan []models.Game) {
	var games []models.Game
	now := s.now()
	for _, e := range s.schedule() {
		t, err := time.Parse(time.RFC3339, e.game.DateTime)
		if err != nil || t.Local().Format("2006-01-02") != date {
			continue
		}
		games = append(games, gameFromSchedule(e.tournamentID, e.game, e.known, now))
	}
	ret <- games
}

// GetGameUpdate reads the game document and returns the new state. The
// returned OldState carries, as its scores, the scores already counted for
// this game, so the score diff GetEvents sees is exactly the goals to
// announce (see the package comment for the rules). On any error the state
// is returned unchanged.
func (s *IIHFService) GetGameUpdate(game models.Game, ret chan models.GameUpdate) {
	ret <- s.gameUpdate(game)
}

func (s *IIHFService) gameUpdate(game models.Game) models.GameUpdate {
	unchanged := models.GameUpdate{OldState: game.CurrentState, NewState: game.CurrentState}
	tid, number, err := parseGameCode(game.GameCode)
	if err != nil {
		logger.Warn(err.Error())
		return unchanged
	}
	detail, err := s.Client.GetGame(tid, number)
	if err != nil {
		logger.Warnf("IIHF game %s update unavailable: %v", game.GameCode, err)
		return unchanged
	}
	known := s.teamNames(tid)
	return s.applyDetail(game, detail, known)
}

// applyDetail is the pure part of GetGameUpdate, split out for tests.
func (s *IIHFService) applyDetail(game models.Game, detail iihf.Game, known map[string]string) models.GameUpdate {
	old := game.CurrentState
	if seq := detail.State.Sequence; seq.Valid {
		s.mu.Lock()
		mark, seen := s.marks[game.GameCode]
		stale := seen && seq.Value < mark.sequence
		s.mu.Unlock()
		if stale {
			logger.Warnf("IIHF game %s: ignoring an older copy (sequence %d < %d)", game.GameCode, seq.Value, mark.sequence)
			return models.GameUpdate{OldState: old, NewState: old}
		}
	}
	next := old
	next.FetchedAt = s.now()
	if detail.HomeTeamCode != "" && detail.HomeTeamCode != old.Home.Team.TeamCode {
		next.Home.Team = makeTeam(detail.HomeTeamCode, known)
	}
	if detail.GuestTeamCode != "" && detail.GuestTeamCode != old.Away.Team.TeamCode {
		next.Away.Team = makeTeam(detail.GuestTeamCode, known)
	}
	st := detail.State
	if st.HomeScore.Valid {
		next.Home.Score = st.HomeScore.Value
	}
	if st.GuestScore.Valid {
		next.Away.Score = st.GuestScore.Value
	}
	if status, ok := mapStatus(st.Status); !ok {
		logger.Warnf("IIHF game %s has unknown status %q; keeping %v", game.GameCode, st.Status, old.Status)
	} else if statusRank(status) >= statusRank(old.Status) {
		next.Status = status
	}
	shootout := st.Shootout || old.PeriodType == "SHOOTOUT"
	next.PeriodType = periodType(st.Overtime || old.PeriodType == "OVERTIME", shootout)
	if st.StatusText != "" {
		next.Clock, next.TimeRemaining = st.StatusText, st.StatusText
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.marks == nil {
		s.marks = map[string]goalMark{}
	}
	mark, seen := s.marks[game.GameCode]
	if !seen {
		// First sight: what is on the board is history, not news.
		mark = goalMark{home: max(old.Home.Score, next.Home.Score), away: max(old.Away.Score, next.Away.Score)}
	}
	counted := old
	counted.Home.Score, counted.Away.Score = mark.home, mark.away
	if shootout {
		// Shootout goals are not announced; count them so they never fire later.
		counted.Home.Score = max(mark.home, next.Home.Score)
		counted.Away.Score = max(mark.away, next.Away.Score)
	}
	mark.home = max(mark.home, next.Home.Score)
	mark.away = max(mark.away, next.Away.Score)
	if detail.State.Sequence.Valid {
		mark.sequence = max(mark.sequence, detail.State.Sequence.Value)
	}
	s.marks[game.GameCode] = mark

	// A decrease leaves the counted score above the new one: no event.
	return models.GameUpdate{OldState: counted, NewState: next}
}

// GetEvents emits one goal event per point a team's score rose above its
// counted score.
func (s *IIHFService) GetEvents(update models.GameUpdate, ret chan []models.Event) {
	events := append(
		s.getGoalEvents(update.OldState.Home, update.NewState.Home, update.NewState.Away.Team),
		s.getGoalEvents(update.OldState.Away, update.NewState.Away, update.NewState.Home.Team)...,
	)
	ret <- events
}

func (s *IIHFService) getGoalEvents(oldState, newState models.TeamState, opponent models.Team) []models.Event {
	events := []models.Event{}
	team := newState.Team
	for i := 0; i < newState.Score-oldState.Score; i++ {
		events = append(events, models.Event{
			TeamCode:     team.TeamCode,
			TeamName:     team.TeamName,
			TeamHash:     team.GetTeamHash(),
			LeagueId:     models.LeagueIdIIHF,
			LeagueName:   s.GetLeagueName(),
			OpponentCode: opponent.TeamCode,
			OpponentName: opponent.TeamName,
			OpponentHash: opponent.GetTeamHash(),
		})
	}
	return events
}

// fallbackTeams is used by Teams when no tournament team list can be read.
var fallbackTeams = map[string]string{
	"CAN": "Canada", "USA": "United States", "SWE": "Sweden", "FIN": "Finland",
	"CZE": "Czechia", "SVK": "Slovakia", "SUI": "Switzerland", "GER": "Germany",
	"LAT": "Latvia", "NOR": "Norway", "DEN": "Denmark", "KAZ": "Kazakhstan",
	"AUT": "Austria", "FRA": "France",
}

// TeamOption is one entry of the team picker.
type TeamOption struct {
	Code string
	Name string
}

// Teams lists the real teams of the configured tournaments, sorted by name,
// for the team picker. Placeholders never appear.
func (s *IIHFService) Teams() []TeamOption {
	all := map[string]string{}
	for _, tid := range s.tournamentIDs() {
		for code, name := range s.teamNames(tid) {
			all[code] = name
		}
	}
	if len(all) == 0 {
		all = fallbackTeams
	}
	out := make([]TeamOption, 0, len(all))
	for code, name := range all {
		out = append(out, TeamOption{Code: code, Name: name})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}
