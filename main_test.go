package main

import (
	"os"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"goalfeed/config"
	"goalfeed/models"
	"goalfeed/services/leagues"
	"goalfeed/targets/memoryStore"
)

// MockLeagueService for testing
type MockLeagueService struct {
	leagueName string
	games      []models.Game
}

func (m *MockLeagueService) GetLeagueName() string {
	return m.leagueName
}

func (m *MockLeagueService) GetActiveGames(ch chan []models.Game) {
	ch <- m.games
}

func (m *MockLeagueService) GetUpcomingGames(ch chan []models.Game) {
	ch <- m.games
}

func (m *MockLeagueService) GetGamesByDate(date string, ch chan []models.Game) {
	ch <- m.games
}

func (m *MockLeagueService) GetGameUpdate(game models.Game, ch chan models.GameUpdate) {
	ch <- models.GameUpdate{
		OldState: game.CurrentState,
		NewState: game.CurrentState,
	}
}

func (m *MockLeagueService) GetEvents(update models.GameUpdate, ch chan []models.Event) {
	ch <- []models.Event{}
}

// Test Helpers

// waitBackground waits for every goroutine started through goBackground
// (game checks, event sends, ticker tasks) to finish, so a test does not
// reset shared state (config, leagueServices, hooks) under them.
func waitBackground(t *testing.T) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		background.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("background goroutines did not finish within 30s")
	}
}

// stopTickers stops tm's tickers when the test ends and waits for any task
// they already started.
func stopTickers(t *testing.T, tm *TickerManager) {
	t.Cleanup(func() {
		tm.Stop()
		tm.WaitForCompletion()
		waitBackground(t)
	})
}

func setupTest(t *testing.T) {
	waitBackground(t)
	t.Cleanup(func() { waitBackground(t) })
	config.Reset()
	memoryStore.SetActiveGameKeys([]string{})

	// Initialize league services with mock services for testing
	leagueServices = map[int]leagues.ILeagueService{
		int(models.LeagueIdNHL): &MockLeagueService{},
		int(models.LeagueIdMLB): &MockLeagueService{},
		int(models.LeagueIdNFL): &MockLeagueService{},
		int(models.LeagueIdCFL): &MockLeagueService{},
	}
}

func createTestGame(leagueId models.League, homeTeam, awayTeam string) models.Game {
	return models.Game{
		LeagueId: leagueId,
		CurrentState: models.GameState{
			Home: models.TeamState{
				Team:  models.Team{TeamCode: homeTeam},
				Score: 0,
			},
			Away: models.TeamState{
				Team:  models.Team{TeamCode: awayTeam},
				Score: 0,
			},
			Status: models.GameStatus(models.StatusActive),
		},
	}
}

// Test teamIsMonitoredByLeague function
func TestTeamIsMonitoredByLeague(t *testing.T) {
	// Reset viper before each test
	defer config.Reset()

	// Test with command-line arguments
	config.Set("watch.nhl", []string{"WPG"})
	config.Set("watch.mlb", []string{"TOR"})
	assert.True(t, teamIsMonitoredByLeague("WPG", "nhl"), "Expected WPG to be monitored for NHL based on command-line arguments")

	// Test with different cases
	assert.True(t, teamIsMonitoredByLeague("wpg", "nhl"), "Expected wpg (in lowercase) to be monitored for NHL")
	assert.True(t, teamIsMonitoredByLeague("WpG", "nhl"), "Expected WpG (in mixed case) to be monitored for NHL")

	// Test with configuration
	config.SetConfigNameAndPath("config.example", ".")
	err := config.ReadInConfig()
	if err != nil {
		t.Fatalf("Error reading config: %v", err)
	}
	assert.True(t, teamIsMonitoredByLeague("TOR", "mlb"), "Expected TOR to be monitored for MLB based on environment variable")
	assert.True(t, teamIsMonitoredByLeague("WPG", "nhl"), "Expected WPG to be monitored for NHL based on environment variable")
	assert.False(t, teamIsMonitoredByLeague("TOR", "nhl"), "Expected TOR to NOT be monitored for NHL based on environment variable")

	// Test with environment variables
	os.Setenv("WATCH_NHL", "WPG")
	os.Setenv("WATCH_MLB", "TOR")
	config.EnableEnv()
	assert.True(t, teamIsMonitoredByLeague("TOR", "mlb"), "Expected TOR to be monitored for MLB based on environment variable")
	assert.True(t, teamIsMonitoredByLeague("WPG", "nhl"), "Expected WPG to be monitored for NHL based on environment variable")
	assert.False(t, teamIsMonitoredByLeague("TOR", "nhl"), "Expected TOR to NOT be monitored for NHL based on environment variable")

	// Test with wildcard "*"
	config.Reset()
	config.Set("watch.nhl", []string{"*"})
	assert.True(t, teamIsMonitoredByLeague("ANY", "nhl"), "Expected any team to be monitored when wildcard is used")
	assert.True(t, teamIsMonitoredByLeague("TOR", "nhl"), "Expected TOR to be monitored when wildcard is used")
	assert.True(t, teamIsMonitoredByLeague("WPG", "nhl"), "Expected WPG to be monitored when wildcard is used")
}

func TestInitialize(t *testing.T) {
	setupTest(t)

	// Test initialization of league services
	initialize()

	// We can't directly test the leagueServices map since it's not exported
	// But we can test that initialize() runs without error
}

func TestGameIsMonitored(t *testing.T) {
	setupTest(t)

	game := createTestGame(models.LeagueIdNHL, "WPG", "TOR")

	// Test when game is not monitored
	assert.False(t, gameIsMonitored(game))

	// Test when game is monitored
	memoryStore.AppendActiveGame(game)
	assert.True(t, gameIsMonitored(game))
}

func TestSendTestGoal_Enabled(t *testing.T) {
	setupTest(t)

	// Test with test-goals enabled
	config.Set("test-goals", true)
	assert.NotPanics(t, func() {
		sendTestGoal()
		waitBackground(t)
	})
}

func TestPublishSchedules(t *testing.T) {
	setupTest(t)

	// Test that publishSchedules runs without error
	assert.NotPanics(t, func() {
		publishSchedules()
	})
}

func TestCheckLeaguesForActiveGames(t *testing.T) {
	setupTest(t)

	// Test that checkLeaguesForActiveGames runs without error
	assert.NotPanics(t, func() {
		checkLeaguesForActiveGames()
	})
}

func TestWatchActiveGames(t *testing.T) {
	setupTest(t)

	// Test with no active games
	assert.NotPanics(t, func() {
		watchActiveGames()
	})

	// Test with active games
	game := createTestGame(models.LeagueIdNHL, "WPG", "TOR")
	memoryStore.AppendActiveGame(game)
	assert.NotPanics(t, func() {
		watchActiveGames()
	})
}

func TestFireGoalEvents(t *testing.T) {
	setupTest(t)

	// Create test game
	game := createTestGame(models.LeagueIdNHL, "WPG", "TOR")

	// Create test events
	events := make(chan []models.Event)
	go func() {
		events <- []models.Event{
			{
				TeamCode:    "WPG",
				TeamName:    "Winnipeg Jets",
				LeagueId:    models.LeagueIdNHL,
				LeagueName:  "NHL",
				Type:        models.EventTypeGoal,
				Description: "Goal scored!",
			},
		}
	}()

	// Test that fireGoalEvents runs without error
	assert.NotPanics(t, func() {
		fireGoalEvents(events, game)
	})
}

func TestRunTickers(t *testing.T) {
	setupTest(t)

	// Test that runTickers runs without error
	// Note: This test will run for a short time due to tickers
	tm := NewTickerManager()
	done := make(chan struct{})
	assert.NotPanics(t, func() {
		go func() {
			runTickersWith(tm)
			close(done)
		}()
		// Let it run for a short time
		time.Sleep(100 * time.Millisecond)
	})
	tm.Stop()
	<-done

}

func TestCheckGame_GameNotFound(t *testing.T) {
	setupTest(t)

	// Test with non-existent game
	assert.NotPanics(t, func() {
		checkGame("non-existent-game")
	})
}

func TestCheckGame_ExistingGame(t *testing.T) {
	setupTest(t)

	// Test with existing game
	game := createTestGame(models.LeagueIdNHL, "WPG", "TOR")
	memoryStore.AppendActiveGame(game)
	assert.NotPanics(t, func() {
		checkGame(game.GetGameKey())
	})
}

func TestCheckGame_PeriodChange(t *testing.T) {
	setupTest(t)

	// Create a game with period 1
	game := createTestGame(models.LeagueIdNHL, "WPG", "TOR")
	game.CurrentState.Period = 1
	memoryStore.AppendActiveGame(game)

	// Mock the service to return a period change
	mockService := &MockLeagueService{
		leagueName: "NHL",
		games: []models.Game{
			createTestGame(models.LeagueIdNHL, "WPG", "TOR"),
		},
	}
	leagueServices[models.LeagueIdNHL] = mockService

	assert.NotPanics(t, func() {
		checkGame(game.GetGameKey())
	})
}

func TestCheckGame_StatusChange(t *testing.T) {
	setupTest(t)

	// Create a game with upcoming status
	game := createTestGame(models.LeagueIdNHL, "WPG", "TOR")
	game.CurrentState.Status = models.StatusUpcoming
	memoryStore.AppendActiveGame(game)

	// Mock the service to return a status change
	mockService := &MockLeagueService{
		leagueName: "NHL",
		games: []models.Game{
			createTestGame(models.LeagueIdNHL, "WPG", "TOR"),
		},
	}
	leagueServices[models.LeagueIdNHL] = mockService

	assert.NotPanics(t, func() {
		checkGame(game.GetGameKey())
	})
}

func TestCheckGame_GameEnded(t *testing.T) {
	setupTest(t)

	// Create a game with active status
	game := createTestGame(models.LeagueIdNHL, "WPG", "TOR")
	game.CurrentState.Status = models.StatusActive
	memoryStore.AppendActiveGame(game)

	// Mock the service to return an ended game
	mockService := &MockLeagueService{
		leagueName: "NHL",
		games: []models.Game{
			createTestGame(models.LeagueIdNHL, "WPG", "TOR"),
		},
	}
	leagueServices[models.LeagueIdNHL] = mockService

	assert.NotPanics(t, func() {
		checkGame(game.GetGameKey())
	})
}

func TestCheckGame_PeriodChange2(t *testing.T) {
	setupTest(t)

	// Create a game with period 1
	game := createTestGame(models.LeagueIdNHL, "WPG", "TOR")
	game.CurrentState.Period = 1
	memoryStore.AppendActiveGame(game)

	// Mock the service to return a period change
	mockService := &MockLeagueService{
		leagueName: "NHL",
		games: []models.Game{
			createTestGame(models.LeagueIdNHL, "WPG", "TOR"),
		},
	}
	leagueServices[models.LeagueIdNHL] = mockService

	assert.NotPanics(t, func() {
		checkGame(game.GetGameKey())
	})
}

func TestCheckGame_StatusChange2(t *testing.T) {
	setupTest(t)

	// Create a game with upcoming status
	game := createTestGame(models.LeagueIdNHL, "WPG", "TOR")
	game.CurrentState.Status = models.StatusUpcoming
	memoryStore.AppendActiveGame(game)

	// Mock the service to return a status change
	mockService := &MockLeagueService{
		leagueName: "NHL",
		games: []models.Game{
			createTestGame(models.LeagueIdNHL, "WPG", "TOR"),
		},
	}
	leagueServices[models.LeagueIdNHL] = mockService

	assert.NotPanics(t, func() {
		checkGame(game.GetGameKey())
	})
}

func TestCheckGame_GameEnded2(t *testing.T) {
	setupTest(t)

	// Create a game with active status
	game := createTestGame(models.LeagueIdNHL, "WPG", "TOR")
	game.CurrentState.Status = models.StatusActive
	memoryStore.AppendActiveGame(game)

	// Mock the service to return an ended game
	mockService := &MockLeagueService{
		leagueName: "NHL",
		games: []models.Game{
			createTestGame(models.LeagueIdNHL, "WPG", "TOR"),
		},
	}
	leagueServices[models.LeagueIdNHL] = mockService

	assert.NotPanics(t, func() {
		checkGame(game.GetGameKey())
	})
}

func TestCheckGame_SameState2(t *testing.T) {
	setupTest(t)

	// Create a game
	game := createTestGame(models.LeagueIdNHL, "WPG", "TOR")
	memoryStore.AppendActiveGame(game)

	// Mock the service to return the same state
	mockService := &MockLeagueService{
		leagueName: "NHL",
		games: []models.Game{
			createTestGame(models.LeagueIdNHL, "WPG", "TOR"),
		},
	}
	leagueServices[models.LeagueIdNHL] = mockService

	assert.NotPanics(t, func() {
		checkGame(game.GetGameKey())
	})
}

func TestCheckForNewActiveGames(t *testing.T) {
	setupTest(t)

	// Create a mock service
	mockService := &MockLeagueService{
		leagueName: "NHL",
		games: []models.Game{
			createTestGame(models.LeagueIdNHL, "WPG", "TOR"),
		},
	}

	// Test that checkForNewActiveGames runs without error
	assert.NotPanics(t, func() {
		checkForNewActiveGames(mockService)
	})
}

func TestPublishSchedulesWithTeams(t *testing.T) {
	setupTest(t)

	// Set up teams to watch
	config.Set("watch.nhl", []string{"WPG"})
	config.Set("watch.mlb", []string{"TOR"})

	// Test that publishSchedules runs without error
	assert.NotPanics(t, func() {
		publishSchedules()
	})
}

func TestFireGoalEvents2(t *testing.T) {
	setupTest(t)

	// Create a test game
	game := createTestGame(models.LeagueIdNHL, "WPG", "TOR")

	// Create a channel for events
	events := make(chan []models.Event, 1)

	// Create test events
	testEvents := []models.Event{
		{
			Type:        "GOAL",
			Description: "Test goal",
			TeamCode:    "WPG",
			GameCode:    game.GameCode,
		},
	}

	// Send events to the channel
	events <- testEvents

	// Test that fireGoalEvents runs without error
	assert.NotPanics(t, func() {
		fireGoalEvents(events, game)
	})

	// Close the channel
	close(events)
}

func TestFireGoalEvents_TeamNotMonitored(t *testing.T) {
	setupTest(t)

	// Create a test game
	game := createTestGame(models.LeagueIdNHL, "WPG", "TOR")

	// Set up teams to watch (excluding WPG)
	config.Set("watch.nhl", []string{"TOR"})

	// Create a channel for events
	events := make(chan []models.Event, 1)

	// Create test events for WPG (not monitored)
	testEvents := []models.Event{
		{
			Type:        "GOAL",
			Description: "Test goal",
			TeamCode:    "WPG",
			GameCode:    game.GameCode,
		},
	}

	// Send events to the channel
	events <- testEvents

	// Test that fireGoalEvents runs without error
	assert.NotPanics(t, func() {
		fireGoalEvents(events, game)
	})

	// Close the channel
	close(events)
}

func TestFireGoalEvents_AllTeamsMonitored(t *testing.T) {
	setupTest(t)

	// Create a test game
	game := createTestGame(models.LeagueIdNHL, "WPG", "TOR")

	// Set up to watch all teams
	config.Set("watch.nhl", []string{"*"})

	// Create a channel for events
	events := make(chan []models.Event, 1)

	// Create test events
	testEvents := []models.Event{
		{
			Type:        "GOAL",
			Description: "Test goal",
			TeamCode:    "WPG",
			GameCode:    game.GameCode,
		},
	}

	// Send events to the channel
	events <- testEvents

	// Test that fireGoalEvents runs without error
	assert.NotPanics(t, func() {
		fireGoalEvents(events, game)
	})

	// Close the channel
	close(events)
}

func TestFireGoalEvents_MultipleEvents(t *testing.T) {
	setupTest(t)

	// Create a test game
	game := createTestGame(models.LeagueIdNHL, "WPG", "TOR")

	// Set up teams to watch
	config.Set("watch.nhl", []string{"WPG", "TOR"})

	// Create a channel for events
	events := make(chan []models.Event, 1)

	// Create multiple test events
	testEvents := []models.Event{
		{
			Type:        "GOAL",
			Description: "Test goal 1",
			TeamCode:    "WPG",
			GameCode:    game.GameCode,
		},
		{
			Type:        "GOAL",
			Description: "Test goal 2",
			TeamCode:    "TOR",
			GameCode:    game.GameCode,
		},
	}

	// Send events to the channel
	events <- testEvents

	// Test that fireGoalEvents runs without error
	assert.NotPanics(t, func() {
		fireGoalEvents(events, game)
	})

	// Close the channel
	close(events)
}

func TestFireGoalEvents_EmptyEvents(t *testing.T) {
	setupTest(t)

	// Create a test game
	game := createTestGame(models.LeagueIdNHL, "WPG", "TOR")

	// Set up teams to watch
	config.Set("watch.nhl", []string{"WPG"})

	// Create a channel for events
	events := make(chan []models.Event, 1)

	// Create empty test events
	testEvents := []models.Event{}

	// Send events to the channel
	events <- testEvents

	// Test that fireGoalEvents runs without error
	assert.NotPanics(t, func() {
		fireGoalEvents(events, game)
	})

	// Close the channel
	close(events)
}

func TestTeamIsMonitoredByLeague2(t *testing.T) {
	setupTest(t)

	// Test with specific team
	config.Set("watch.nhl", []string{"WPG"})
	assert.True(t, teamIsMonitoredByLeague("WPG", "NHL"))
	assert.False(t, teamIsMonitoredByLeague("TOR", "NHL"))

	// Test with all teams wildcard
	config.Set("watch.nhl", []string{"*"})
	assert.True(t, teamIsMonitoredByLeague("WPG", "NHL"))
	assert.True(t, teamIsMonitoredByLeague("TOR", "NHL"))

	// Test case insensitive
	config.Set("watch.nhl", []string{"wpg"})
	assert.True(t, teamIsMonitoredByLeague("WPG", "NHL"))
	assert.True(t, teamIsMonitoredByLeague("wpg", "NHL"))

	// Test with empty watch list
	config.Set("watch.nhl", []string{})
	assert.False(t, teamIsMonitoredByLeague("WPG", "NHL"))
}

func TestLeagueNameToWatchConfigKey_OlympicHockey(t *testing.T) {
	// Olympic Men's Hockey -> olympic_men
	assert.Equal(t, "olympic_men", leagueNameToWatchConfigKey("Olympic Men's Hockey"))
	assert.Equal(t, "olympic_men", leagueNameToWatchConfigKey("olympic men's hockey"))
	// Olympic Women's Hockey -> olympic_women (check women before men)
	assert.Equal(t, "olympic_women", leagueNameToWatchConfigKey("Olympic Women's Hockey"))
	assert.Equal(t, "olympic_women", leagueNameToWatchConfigKey("olympic women's hockey"))
	// Other leagues unchanged (lowercase)
	assert.Equal(t, "nhl", leagueNameToWatchConfigKey("NHL"))
}

func TestTeamIsMonitoredByLeague_OlympicHockey(t *testing.T) {
	setupTest(t)
	config.Set("watch.olympic_men", []string{"CAN", "USA"})
	config.Set("watch.olympic_women", []string{"CAN"})
	assert.True(t, teamIsMonitoredByLeague("CAN", "Olympic Men's Hockey"))
	assert.True(t, teamIsMonitoredByLeague("USA", "Olympic Men's Hockey"))
	assert.False(t, teamIsMonitoredByLeague("SWE", "Olympic Men's Hockey"))
	assert.True(t, teamIsMonitoredByLeague("CAN", "Olympic Women's Hockey"))
	assert.False(t, teamIsMonitoredByLeague("USA", "Olympic Women's Hockey"))
}

func TestCheckForNewActiveGames_TeamsMonitored(t *testing.T) {
	setupTest(t)

	// Create a mock service
	mockService := &MockLeagueService{
		leagueName: "NHL",
		games: []models.Game{
			createTestGame(models.LeagueIdNHL, "WPG", "TOR"),
		},
	}

	// Set up teams to watch
	config.Set("watch.nhl", []string{"WPG"})

	// Test that checkForNewActiveGames runs without error
	assert.NotPanics(t, func() {
		checkForNewActiveGames(mockService)
	})
}

func TestCheckForNewActiveGames_TeamsNotMonitored(t *testing.T) {
	setupTest(t)

	// Create a mock service
	mockService := &MockLeagueService{
		leagueName: "NHL",
		games: []models.Game{
			createTestGame(models.LeagueIdNHL, "WPG", "TOR"),
		},
	}

	// Set up teams to watch (different teams)
	config.Set("watch.nhl", []string{"BOS"})

	// Test that checkForNewActiveGames runs without error
	assert.NotPanics(t, func() {
		checkForNewActiveGames(mockService)
	})
}

func TestCheckForNewActiveGames_GameAlreadyMonitored(t *testing.T) {
	setupTest(t)

	// Create a mock service
	mockService := &MockLeagueService{
		leagueName: "NHL",
		games: []models.Game{
			createTestGame(models.LeagueIdNHL, "WPG", "TOR"),
		},
	}

	// Set up teams to watch
	config.Set("watch.nhl", []string{"WPG"})

	// Add the game to active games first
	game := createTestGame(models.LeagueIdNHL, "WPG", "TOR")
	memoryStore.AppendActiveGame(game)

	// Test that checkForNewActiveGames runs without error
	assert.NotPanics(t, func() {
		checkForNewActiveGames(mockService)
	})
}

// TickerManager Tests
func TestNewTickerManager(t *testing.T) {
	tm := NewTickerManager()

	assert.NotNil(t, tm)
	assert.NotNil(t, tm.tickers)
	assert.Len(t, tm.tickers, 5) // Should have 5 default tickers

	// Verify default ticker configurations
	assert.Equal(t, 1*time.Minute, tm.tickers[0].Duration)
	assert.Equal(t, 1*time.Second, tm.tickers[1].Duration)
	assert.Equal(t, 1*time.Minute, tm.tickers[2].Duration)
	assert.Equal(t, 10*time.Minute, tm.tickers[3].Duration)
	assert.Equal(t, 5*time.Second, tm.tickers[4].Duration)
}

func TestTickerManager_AddTicker(t *testing.T) {
	tm := NewTickerManager()
	initialCount := len(tm.tickers)

	// Add a new ticker
	testTask := func() {}
	tm.AddTicker(30*time.Second, testTask)

	assert.Len(t, tm.tickers, initialCount+1)
	assert.Equal(t, 30*time.Second, tm.tickers[len(tm.tickers)-1].Duration)
	assert.NotNil(t, tm.tickers[len(tm.tickers)-1].Task)
}

func TestTickerManager_StartTicker(t *testing.T) {
	tm := NewTickerManager()
	stopTickers(t, tm)

	// Create a test ticker with a very short duration
	testTask := func() {}
	config := TickerConfig{
		Duration: 10 * time.Millisecond,
		Task:     testTask,
	}

	// This test verifies the function doesn't panic
	assert.NotPanics(t, func() {
		tm.StartTicker(config)
	})
}

func TestTickerManager_StartAllTickers(t *testing.T) {
	tm := NewTickerManager()
	stopTickers(t, tm)

	// This test verifies the function doesn't panic
	assert.NotPanics(t, func() {
		tm.StartAllTickers()
	})
}

func TestTickerManager_WaitForCompletion(t *testing.T) {
	tm := NewTickerManager()
	stopTickers(t, tm)

	// Add a ticker that will complete quickly. The send must not block:
	// nothing reads done, and every tick starts another task.
	done := make(chan bool, 1)
	tm.AddTicker(10*time.Millisecond, func() {
		select {
		case done <- true:
		default:
		}
	})
	tm.StartAllTickers()

	// Wait a bit for the ticker to start
	time.Sleep(20 * time.Millisecond)

	// WaitForCompletion should not block indefinitely if no active tickers
	// Since we started tickers, we should be able to wait
	// Use a timeout to prevent hanging
	waitDone := make(chan bool)
	go func() {
		tm.WaitForCompletion()
		waitDone <- true
	}()

	// Wait for either completion or timeout
	select {
	case <-waitDone:
		// Success - WaitForCompletion completed
	case <-time.After(100 * time.Millisecond):
		// Timeout - this is expected since tickers run indefinitely
		// The test verifies WaitForCompletion doesn't panic
	}
}

func TestTickerManager_EdgeCases(t *testing.T) {
	tests := []struct {
		name     string
		duration time.Duration
		task     func()
	}{
		{"Zero duration", 0, func() {}},
		{"Very short duration", 1 * time.Nanosecond, func() {}},
		{"Very long duration", 24 * time.Hour, func() {}},
		{"Nil task", 1 * time.Second, nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tm := NewTickerManager()

			// Test adding ticker with edge case values
			assert.NotPanics(t, func() {
				tm.AddTicker(tt.duration, tt.task)
			})

			// Verify the ticker was added
			assert.Len(t, tm.tickers, 6) // 5 default + 1 added
		})
	}
}

func TestTickerManager_Concurrency(t *testing.T) {
	tm := NewTickerManager()

	// Test concurrent access to the ticker manager
	var wg sync.WaitGroup

	// Add multiple tickers concurrently
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			tm.AddTicker(time.Duration(i+1)*time.Second, func() {})
		}(i)
	}

	wg.Wait()

	// Should have 5 default + 10 added = 15 tickers
	assert.Len(t, tm.tickers, 15)
}

func TestTickerManager_Integration(t *testing.T) {
	// Test the integration of multiple methods
	tm := NewTickerManager()

	// Add a custom ticker
	customTask := func() {}
	tm.AddTicker(100*time.Millisecond, customTask)

	// Verify the ticker was added
	assert.Len(t, tm.tickers, 6)
	assert.Equal(t, 100*time.Millisecond, tm.tickers[5].Duration)
	assert.NotNil(t, tm.tickers[5].Task)
}

func TestTickerManager_MethodChaining(t *testing.T) {
	// Test that methods can be called in sequence
	tm := NewTickerManager()

	// Test method chaining
	assert.NotPanics(t, func() {
		tm.AddTicker(1*time.Second, func() {})
		tm.AddTicker(2*time.Second, func() {})
		tm.AddTicker(3*time.Second, func() {})
	})

	// Verify all tickers were added
	assert.Len(t, tm.tickers, 8) // 5 default + 3 added
}

func TestTickerManager_DefaultTickers(t *testing.T) {
	tm := NewTickerManager()

	// Verify all default tickers are present
	expectedDurations := []time.Duration{
		1 * time.Minute,  // checkLeaguesForActiveGames
		1 * time.Second,  // watchActiveGames
		1 * time.Minute,  // sendTestGoal
		10 * time.Minute, // publishSchedules
		5 * time.Second,  // refresh ticker
	}

	for i, expectedDuration := range expectedDurations {
		assert.Equal(t, expectedDuration, tm.tickers[i].Duration)
		assert.NotNil(t, tm.tickers[i].Task)
	}
}

func TestTickerManager_RefreshTicker(t *testing.T) {
	setupTest(t)

	// Test the refresh ticker functionality
	// The 5th ticker (index 4) is the refresh ticker
	tm := NewTickerManager()
	refreshTicker := tm.tickers[4]

	// Set needRefresh to true to test the refresh path
	needRefresh = true

	// Execute the refresh ticker task
	assert.NotPanics(t, func() {
		refreshTicker.Task()
	})

	// Verify needRefresh was reset
	assert.False(t, needRefresh)

	// Test when needRefresh is false (should not call checkLeaguesForActiveGames)
	needRefresh = false
	assert.NotPanics(t, func() {
		refreshTicker.Task()
	})
}

// TestCheckGame_PublishesTeamSensorsEveryPoll guards the regression from
// e12fbade, where the live call to PublishTeamSensors was deleted with
// main_refactored.go and Home Assistant sensors froze at their startup
// baseline for every game.
func TestCheckGame_PublishesTeamSensorsEveryPoll(t *testing.T) {
	setupTest(t)
	var published []models.Game
	var ended []models.Game
	oldPub, oldEnd := teamSensorPublisher, endOfGamePublisher
	teamSensorPublisher = func(g models.Game) { published = append(published, g) }
	endOfGamePublisher = func(g models.Game) { ended = append(ended, g) }
	defer func() {
		waitBackground(t)
		teamSensorPublisher, endOfGamePublisher = oldPub, oldEnd
	}()

	game := createTestGame(models.LeagueIdNHL, "WPG", "TOR")
	game.CurrentState.Status = models.StatusActive
	game.CurrentState.Home.Score = 2
	memoryStore.AppendActiveGame(game)

	checkGame(game.GetGameKey())

	if assert.Len(t, published, 1) {
		assert.Equal(t, 2, published[0].CurrentState.Home.Score)
	}
	assert.Empty(t, ended, "an active game must not get the end-of-game reset")
}

func TestCheckGame_PublishesEndOfGameResetWhenFinal(t *testing.T) {
	setupTest(t)
	var order []string
	oldPub, oldEnd := teamSensorPublisher, endOfGamePublisher
	teamSensorPublisher = func(models.Game) { order = append(order, "sensors") }
	endOfGamePublisher = func(models.Game) { order = append(order, "reset") }
	defer func() {
		waitBackground(t)
		teamSensorPublisher, endOfGamePublisher = oldPub, oldEnd
	}()

	game := createTestGame(models.LeagueIdNHL, "WPG", "TOR")
	game.CurrentState.Status = models.StatusEnded
	memoryStore.AppendActiveGame(game)

	checkGame(game.GetGameKey())

	// Final numbers first, then the reset, never the other way round.
	assert.Equal(t, []string{"sensors", "reset"}, order)
}

func TestFireGoalEvents_GoalfeedGoalMatchesEachScorer(t *testing.T) {
	setupTest(t)
	config.Set("watch.nhl", []string{"WPG"})
	leagueServices[int(models.LeagueIdNHL)] = &MockLeagueService{leagueName: "NHL"}

	type sent struct {
		kind string
		data map[string]interface{}
	}
	got := make(chan sent, 4)
	oldEv, oldCustom := eventSender, customEventSender
	eventSender = func(models.Event) {}
	customEventSender = func(kind string, data map[string]interface{}) { got <- sent{kind, data} }
	defer func() {
		waitBackground(t)
		eventSender, customEventSender = oldEv, oldCustom
	}()

	// WPG went 1 -> 3 in one poll; the summary lists both goals, and NJD's
	// 1-0 opener before them.
	game := createTestGame(models.LeagueIdNHL, "WPG", "NJD")
	game.CurrentState.Home.Score = 3
	game.CurrentState.Away.Score = 1
	game.CurrentState.Goals = []models.GoalSummary{
		{TeamCode: "WPG", Scorer: "Gabriel Vilardi", HomeScore: 1, AwayScore: 1},
		{TeamCode: "WPG", Scorer: "Kyle Connor", Strength: "PP", Assists: []string{"Josh Morrissey"}, HomeScore: 2, AwayScore: 1},
		{TeamCode: "WPG", Scorer: "Mark Scheifele", Strength: "EV", HomeScore: 3, AwayScore: 1},
	}
	ev := models.Event{TeamCode: "WPG", LeagueId: int(models.LeagueIdNHL), LeagueName: "NHL", OpponentCode: "NJD"}
	events := make(chan []models.Event, 1)
	events <- []models.Event{ev, ev}
	fireGoalEvents(events, game)

	scorers := map[interface{}]map[string]interface{}{}
	for i := 0; i < 2; i++ {
		s := <-got
		assert.Equal(t, "goalfeed_goal", s.kind)
		scorers[s.data["team_score"]] = s.data
	}
	assert.Equal(t, "Kyle Connor", scorers[2]["scorer"])
	assert.Equal(t, "PP", scorers[2]["strength"])
	assert.Equal(t, []string{"Josh Morrissey"}, scorers[2]["assists"])
	assert.Equal(t, "Mark Scheifele", scorers[3]["scorer"])
	assert.Equal(t, 1, scorers[3]["opponent_score"])
	assert.Equal(t, "home", scorers[3]["home_away"])
}

func TestGoalfeedGoalEventData_SummaryNotCaughtUp(t *testing.T) {
	game := createTestGame(models.LeagueIdNHL, "WPG", "NJD")
	game.CurrentState.Home.Score = 1
	ev := models.Event{TeamCode: "WPG", LeagueName: "NHL"}
	data := goalfeedGoalEventData(ev, game, 1)
	assert.Equal(t, "", data["scorer"], "no guessed scorer when the summary lags the score")
	assert.Equal(t, 1, data["team_score"])
	assert.Equal(t, []string{}, data["assists"])
}

func TestFireGoalEvents_GoalfeedGoalIsNHLOnly(t *testing.T) {
	setupTest(t)
	config.Set("watch.mlb", []string{"TOR"})
	leagueServices[int(models.LeagueIdMLB)] = &MockLeagueService{leagueName: "MLB"}
	custom := 0
	oldEv, oldCustom := eventSender, customEventSender
	eventSender = func(models.Event) {}
	customEventSender = func(string, map[string]interface{}) { custom++ }
	defer func() {
		waitBackground(t)
		eventSender, customEventSender = oldEv, oldCustom
	}()

	events := make(chan []models.Event, 1)
	events <- []models.Event{{TeamCode: "TOR", LeagueName: "MLB"}}
	fireGoalEvents(events, createTestGame(models.LeagueIdMLB, "TOR", "NYY"))
	waitBackground(t)
	assert.Equal(t, 0, custom)
}
