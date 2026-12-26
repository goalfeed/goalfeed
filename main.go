package main

import (
	"fmt"
	cflClients "goalfeed/clients/leagues/cfl"
	mlbClients "goalfeed/clients/leagues/mlb"
	nflClients "goalfeed/clients/leagues/nfl"
	nhlClients "goalfeed/clients/leagues/nhl"
	"goalfeed/config"
	"goalfeed/models"
	"goalfeed/services/leagues"
	"goalfeed/services/leagues/cfl"
	"goalfeed/services/leagues/iihf"
	"goalfeed/services/leagues/mlb"
	"goalfeed/services/leagues/nfl"
	"goalfeed/services/leagues/nhl"
	"goalfeed/targets/applog"
	"goalfeed/targets/homeassistant"
	"goalfeed/targets/memoryStore"
	"goalfeed/utils"
	webApi "goalfeed/web/api"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"

	"github.com/joho/godotenv"
)

var version string // This will be populated by the build process

var rootCmd = &cobra.Command{
	Use:   "goalfeed",
	Short: "Goalfeed main application",
	Long:  `Starts the Goalfeed application.`,
	Run: func(cmd *cobra.Command, args []string) {
		// Printed before the structured logger opens, so a first-time user with
		// no config sees one actionable line instead of a wall of game logs.
		if notice := config.MissingConfigNotice(); notice != "" {
			fmt.Fprintln(os.Stderr, notice)
		}
		initialize()
		if config.GetBool("web") {
			runWebMode()
		} else {
			runTickers()
		}
	},
}
var (
	leagueServices                    = map[int]leagues.ILeagueService{}
	needRefresh                       = false
	logger                            = utils.GetLogger()
	eventSender    func(models.Event) = homeassistant.SendEvent // Allow this to be replaced in tests

	// Live Home Assistant state publishers, replaceable in tests. These were
	// dropped from the live path in e12fbade along with main_refactored.go,
	// which left every per-team sensor frozen at its startup baseline during
	// games; checkGame calls them on every poll.
	customEventSender   func(string, map[string]interface{}) = homeassistant.SendCustomEvent
	teamSensorPublisher func(models.Game)                    = homeassistant.PublishTeamSensors
	endOfGamePublisher  func(models.Game)                    = homeassistant.PublishEndOfGameReset
)

// TickerConfig holds configuration for a ticker
type TickerConfig struct {
	Duration time.Duration
	Task     func()
}

// TickerManager handles the complex logic of managing multiple tickers
type TickerManager struct {
	mu       sync.Mutex
	tickers  []TickerConfig
	wg       sync.WaitGroup
	stop     chan struct{}
	stopOnce sync.Once
}

// NewTickerManager creates a new TickerManager instance
func NewTickerManager() *TickerManager {
	return &TickerManager{
		stop: make(chan struct{}),
		tickers: []TickerConfig{
			{1 * time.Minute, checkLeaguesForActiveGames},
			{1 * time.Second, watchActiveGames},
			{1 * time.Minute, sendTestGoal},
			{10 * time.Minute, publishSchedules},
			{5 * time.Second, func() {
				if needRefresh {
					checkLeaguesForActiveGames()
					needRefresh = false
				}
			}},
		},
	}
}

// AddTicker adds a new ticker configuration
func (tm *TickerManager) AddTicker(duration time.Duration, task func()) {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	tm.tickers = append(tm.tickers, TickerConfig{
		Duration: duration,
		Task:     task,
	})
}

// StartTicker starts a single ticker with the given configuration
func (tm *TickerManager) StartTicker(config TickerConfig) {
	tm.wg.Add(1)
	go func(duration time.Duration, task func()) {
		defer tm.wg.Done()
		ticker := time.NewTicker(duration)
		defer ticker.Stop()
		for {
			select {
			case <-tm.stop:
				return
			case <-ticker.C:
				goBackground(task)
			}
		}
	}(config.Duration, config.Task)
}

// StartAllTickers starts all configured tickers
func (tm *TickerManager) StartAllTickers() {
	tm.mu.Lock()
	configs := make([]TickerConfig, len(tm.tickers))
	copy(configs, tm.tickers)
	tm.mu.Unlock()

	for _, config := range configs {
		tm.StartTicker(config)
	}
}

// WaitForCompletion waits for all tickers to complete
func (tm *TickerManager) WaitForCompletion() {
	tm.wg.Wait()
}

// Stop stops every ticker started by this manager (tests; production never
// stops them). Tasks already running are not interrupted.
func (tm *TickerManager) Stop() {
	tm.stopOnce.Do(func() { close(tm.stop) })
}

func init() {
	_ = godotenv.Load()
	rootCmd.PersistentFlags().StringSlice("nhl", []string{}, "NHL teams to watch")
	rootCmd.PersistentFlags().StringSlice("mlb", []string{}, "MLB teams to watch")
	rootCmd.PersistentFlags().StringSlice("cfl", []string{}, "CFL teams to watch")
	rootCmd.PersistentFlags().StringSlice("iihf", []string{}, "IIHF teams to watch (e.g. CAN,USA)")
	rootCmd.PersistentFlags().Bool("test-goals", false, "Enable or disable sending test goals every minute")
	rootCmd.PersistentFlags().Bool("web", false, "Start web interface mode")
	rootCmd.PersistentFlags().String("web-port", "8080", "Port for web interface")

	// Bind these flags to viper
	viper.BindPFlag("watch.nhl", rootCmd.PersistentFlags().Lookup("nhl"))
	viper.BindPFlag("watch.mlb", rootCmd.PersistentFlags().Lookup("mlb"))
	viper.BindPFlag("watch.cfl", rootCmd.PersistentFlags().Lookup("cfl"))
	_ = viper.BindPFlag("watch.iihf", rootCmd.PersistentFlags().Lookup("iihf"))
	viper.BindPFlag("test-goals", rootCmd.PersistentFlags().Lookup("test-goals"))
	viper.BindPFlag("web", rootCmd.PersistentFlags().Lookup("web"))
	viper.BindPFlag("web-port", rootCmd.PersistentFlags().Lookup("web-port"))

}

func main() {
	rootCmd.Version = version
	if err := rootCmd.Execute(); err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
}

func runTickers() {
	runTickersWith(NewTickerManager())
}

func runTickersWith(tm *TickerManager) {
	tm.StartAllTickers()
	tm.WaitForCompletion()
}

func runWebMode() {
	logger.Info("Starting Goalfeed in web mode")

	// Start the web server in a goroutine
	go webApi.StartWebServer(config.GetString("web-port"))

	// Run the normal tickers
	runTickers()
}

func initialize() {
	logger.Info("Puck Drop! Initializing Goalfeed Process")

	leagueServices[models.LeagueIdNHL] = nhl.NHLService{Client: nhlClients.NHLApiClient{}}
	leagueServices[models.LeagueIdMLB] = mlb.MLBService{Client: mlbClients.MLBApiClient{}}
	leagueServices[models.LeagueIdCFL] = cfl.CFLService{Client: cflClients.CFLApiClient{}}
	leagueServices[models.LeagueIdNFL] = nfl.NFLService{Client: nflClients.NFLAPIClient{}}
	// IIHF (World Juniors etc.): one shared service so the poller and the web
	// API share its HTTP cache and goal marks. Tournament ids come from
	// iihf.tournament_ids (default: the 2027 World Juniors).
	leagueServices[models.LeagueIdIIHF] = iihf.Default()
	// OLYMPICS-DISABLED (standards pass v1.0.37): Olympic hockey support is
	// implemented but not yet committed; re-enable by restoring the import and the
	// service registration below. See CHANGELOG [Unreleased] -> Notes.

	logger.Info("Initializing Active Games")
	checkLeaguesForActiveGames()

	// Publish baseline sensors for monitored teams at startup
	homeassistant.PublishBaselineForMonitoredTeams()

	// Start Fastcast listener for NFL if enabled
	nfl.StartNFLFastcast()
}

func checkLeaguesForActiveGames() {
	logger.Info("Updating Active Games")
	for _, service := range leagueServices {
		goBackground(func() { checkForNewActiveGames(service) })
	}
}

func checkForNewActiveGames(service leagues.ILeagueService) {
	logger.Info(fmt.Sprintf("Checking for active %s games", service.GetLeagueName()))
	gamesChan := make(chan []models.Game)
	go service.GetActiveGames(gamesChan)
	for _, game := range <-gamesChan {
		// Check if the home and away teams are being monitored
		if teamIsMonitoredByLeague(game.CurrentState.Home.Team.TeamCode, service.GetLeagueName()) ||
			teamIsMonitoredByLeague(game.CurrentState.Away.Team.TeamCode, service.GetLeagueName()) {
			if !gameIsMonitored(game) {
				logger.Info(fmt.Sprintf("Adding %s game (%s @ %s) to active monitored games", service.GetLeagueName(), game.CurrentState.Away.Team.TeamCode, game.CurrentState.Home.Team.TeamCode))
				memoryStore.SetGame(game)
				memoryStore.AppendActiveGame(game)
				// Immediately broadcast updated games list so UI gets the game right away
				webApi.BroadcastGamesList()
			}
		} else {
			logger.Info(fmt.Sprintf("Skipping %s game (%s @ %s) as teams are not being monitored", service.GetLeagueName(), game.CurrentState.Away.Team.TeamCode, game.CurrentState.Home.Team.TeamCode))
		}
	}
}

func gameIsMonitored(game models.Game) bool {
	for _, activeGameKey := range memoryStore.GetActiveGameKeys() {
		if activeGameKey == game.GetGameKey() {
			return true
		}
	}
	return false
}

func watchActiveGames() {
	for _, gameKey := range memoryStore.GetActiveGameKeys() {
		goBackground(func() { checkGame(gameKey) })
	}
}

func checkGame(gameKey string) {
	game, err := memoryStore.GetGameByGameKey(gameKey)
	if err != nil {
		return
	}

	service := leagueServices[int(game.LeagueId)]
	if service == nil {
		return
	}

	updateChan := make(chan models.GameUpdate)
	go service.GetGameUpdate(game, updateChan)
	gameUpdate := <-updateChan

	// Detect and fire goal events. fireGoalEvents gets the updated game so
	// each event can be matched to its scorer in the new state.
	updatedGame := game
	updatedGame.CurrentState = gameUpdate.NewState
	eventChan := make(chan []models.Event)
	go service.GetEvents(gameUpdate, eventChan)
	goBackground(func() { fireGoalEvents(eventChan, updatedGame) })

	if gameUpdate.NewState.Period != gameUpdate.OldState.Period {
		logger.Info(fmt.Sprintf("Period change detected for %s game %s: %d -> %d", service.GetLeagueName(), game.GameCode, gameUpdate.OldState.Period, gameUpdate.NewState.Period))

		// Fire period change event
		event := models.Event{
			TeamCode:    "",
			TeamName:    "",
			LeagueId:    int(game.LeagueId),
			LeagueName:  service.GetLeagueName(),
			Type:        models.EventTypePeriodStart,
			Description: fmt.Sprintf("Period %d started", gameUpdate.NewState.Period),
		}
		eventSender(event)
	}

	// Update the game with new state
	memoryStore.SetGame(updatedGame)

	// Publish the per-team Home Assistant sensors for this poll. publishEntity
	// dedupes unchanged state, so calling this every poll costs nothing when
	// nothing moved.
	teamSensorPublisher(updatedGame)

	// Remove game from active monitoring if it has ended
	if gameUpdate.NewState.Status == models.StatusEnded {
		endOfGamePublisher(updatedGame)
		logger.Info(fmt.Sprintf("Game %s has ended, removing from active monitoring", gameKey))
		memoryStore.DeleteActiveGame(updatedGame)
		memoryStore.DeleteActiveGameKey(gameKey)
		webApi.BroadcastGamesList()
	}
}

func fireGoalEvents(events chan []models.Event, game models.Game) {
	batch := <-events
	// Score detection emits one event per point, home team first. Count each
	// team's events so the i-th can be matched to the goal that took that
	// team's score to (new score - count + 1 + i).
	perTeam := map[string]int{}
	for _, event := range batch {
		perTeam[event.TeamCode]++
	}
	seen := map[string]int{}
	for _, event := range batch {
		logger.Info(fmt.Sprintf("Event %s: %s", event.Type, event.Description))
		nth := seen[event.TeamCode]
		seen[event.TeamCode]++
		if teamIsMonitoredByLeague(event.TeamCode, leagueServices[int(game.LeagueId)].GetLeagueName()) {
			// Send enhanced event to Home Assistant
			send := eventSender
			goBackground(func() { send(event) })
			if game.LeagueId == models.LeagueIdNHL {
				newScore := teamScore(game.CurrentState, event.TeamCode)
				sendCustom, data := customEventSender, goalfeedGoalEventData(event, game, newScore-perTeam[event.TeamCode]+1+nth)
				goBackground(func() { sendCustom(goalfeedGoalEventType, data) })
			}
			// Append to app log
			goBackground(func() { applog.AppendEvent(event) })
			// Broadcast event to web clients
			webApi.BroadcastEvent(event)
		}
	}
}

// goalfeedGoalEventType is a Home Assistant event fired alongside the
// existing "goal" event for NHL goals. The "goal" event and its payload are a
// downstream contract and are left exactly as they were; this one carries the
// scorer, assists and strength for animations and announcements.
const goalfeedGoalEventType = "goalfeed_goal"

func teamScore(state models.GameState, teamCode string) int {
	if teamCode == state.Home.Team.TeamCode {
		return state.Home.Score
	}
	return state.Away.Score
}

// goalfeedGoalEventData builds the goalfeed_goal payload for the goal that
// took the event team's score to goalScore. The scorer fields are present
// only when the upstream summary already lists that goal; the NHL sometimes
// posts the score a poll before the scorer, and a guessed scorer is worse
// than none.
func goalfeedGoalEventData(event models.Event, game models.Game, goalScore int) map[string]interface{} {
	cs := game.CurrentState
	homeAway := "away"
	opponentScore := cs.Home.Score
	if event.TeamCode == cs.Home.Team.TeamCode {
		homeAway = "home"
		opponentScore = cs.Away.Score
	}
	data := map[string]interface{}{
		"league":         event.LeagueName,
		"league_id":      event.LeagueId,
		"game_code":      game.GameCode,
		"team":           event.TeamCode,
		"team_name":      event.TeamName,
		"opponent":       event.OpponentCode,
		"home_away":      homeAway,
		"team_score":     goalScore,
		"opponent_score": opponentScore,
		"period":         cs.Period,
		"period_type":    cs.PeriodType,
		"clock":          cs.Clock,
		"scorer":         "",
		"assists":        []string{},
		"strength":       "",
		"empty_net":      false,
		"time_in_period": "",
	}
	if g, ok := cs.GoalFor(event.TeamCode, goalScore); ok {
		data["scorer"] = g.Scorer
		data["scorer_goals"] = g.ScorerGoals
		data["assists"] = g.Assists
		data["strength"] = g.Strength
		data["empty_net"] = g.EmptyNet
		data["time_in_period"] = g.TimeInPeriod
		data["shot_type"] = g.ShotType
		data["period"] = g.Period
		data["period_type"] = g.PeriodType
	}
	return data
}

func teamIsMonitoredByLeague(teamCode, leagueName string) bool {
	// Convert leagueName to config key (lowercase, special mapping for Olympic hockey)
	configKey := leagueNameToWatchConfigKey(leagueName)

	// Get the teams to watch for the given league from the configuration
	teamsToWatch := config.GetStringSlice("watch." + configKey)

	// If "*" is in the watch list, monitor all teams for this league
	for _, team := range teamsToWatch {
		if team == "*" {
			return true
		}
	}

	// Check if the teamCode is in the list of teams to watch
	for _, team := range teamsToWatch {
		if strings.EqualFold(team, teamCode) {
			return true
		}
	}

	return false
}

// leagueNameToWatchConfigKey maps league display name to viper config key (watch.<key>)
func leagueNameToWatchConfigKey(leagueName string) string {
	lower := strings.ToLower(leagueName)
	// Olympic Women's Hockey -> olympic_women (check "women" before "men" to avoid substring match)
	if strings.Contains(lower, "olympic") && strings.Contains(lower, "women") {
		return "olympic_women"
	}
	if strings.Contains(lower, "olympic") && strings.Contains(lower, "men") {
		return "olympic_men"
	}
	return lower
}

func sendTestGoal() {
	if !config.GetBool("test-goals") {
		logger.Info("Test goals are disabled. Skipping sending test goal.")
		return
	}
	logger.Info("Sending test goal")
	event := models.Event{
		TeamCode:     "TEST",
		TeamName:     "TEST",
		TeamHash:     "TESTTEST",
		LeagueId:     0,
		LeagueName:   "TEST",
		OpponentCode: "TEST",
		OpponentName: "TEST",
		OpponentHash: "TESTTEST",
	}
	send := eventSender
	goBackground(func() { send(event) })
}

func publishSchedules() {
	logger.Info("Publishing schedule sensors")
	leagueConfigs := []struct {
		id   models.League
		name string
	}{
		{models.LeagueIdNHL, "nhl"},
		{models.LeagueIdMLB, "mlb"},
		{models.LeagueIdCFL, "cfl"},
		{models.LeagueIdNFL, "nfl"},
		{models.LeagueIdIIHF, "iihf"},
		{models.LeagueIdOlympicMensHockey, "olympic_men"},
		{models.LeagueIdOlympicWomensHockey, "olympic_women"},
	}

	for _, lc := range leagueConfigs {
		teams := config.GetStringSlice("watch." + lc.name)
		if len(teams) == 0 {
			continue
		}
		svc := leagueServices[int(lc.id)]
		if svc == nil {
			continue
		}
		ch := make(chan []models.Game)
		go svc.GetUpcomingGames(ch)
		upcoming := <-ch
		for _, g := range upcoming {
			if teamIsMonitoredByLeague(g.CurrentState.Home.Team.TeamCode, lc.name) || teamIsMonitoredByLeague(g.CurrentState.Away.Team.TeamCode, lc.name) {
				if g.CurrentState.Status == models.StatusUpcoming || (!g.GameDetails.GameDate.IsZero() && g.GameDetails.GameDate.After(time.Now().Add(-1*time.Hour))) {
					homeassistant.PublishScheduleSensorsForGame(g)
				}
			}
		}
	}
}

// background counts the goroutines the poll loop starts (ticker tasks, game
// checks, event sends) so tests can wait for them to finish before they reset
// shared state. Production never waits on it; it only adds the bookkeeping.
var background sync.WaitGroup

// goBackground runs f in a new goroutine tracked by background.
func goBackground(f func()) {
	background.Add(1)
	go func() {
		defer background.Done()
		f()
	}()
}
