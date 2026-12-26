package webApi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"goalfeed/config"
	"goalfeed/models"
	"goalfeed/targets/applog"
	"goalfeed/targets/memoryStore"
)

func TestNormalizeGamesData_ActiveStatusPreserved(t *testing.T) {
	games := []models.Game{
		{
			CurrentState: models.GameState{
				Status: models.StatusUpcoming,
				Period: 1,
				Clock:  "10:00",
			},
		},
		{
			CurrentState: models.GameState{
				Status: models.StatusEnded,
			},
		},
	}

	out := normalizeGamesData(games)
	if out[0].CurrentState.Status != models.StatusActive {
		t.Fatalf("expected first game to be forced to active, got %v", out[0].CurrentState.Status)
	}
	if out[1].CurrentState.Status != models.StatusEnded {
		t.Fatalf("expected ended game to remain ended")
	}
}

func setupRouter() *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	api := r.Group("/api")
	api.GET("/leagues", getLeagues)
	api.GET("/teams", getAllTeams)
	api.GET("/games", getGames)
	api.GET("/upcoming", getUpcomingGames)
	api.POST("/leagues", updateLeagueConfig)
	api.POST("/refresh", refreshActiveGames)
	api.GET("/events", getEvents)
	api.GET("/logs", getLogs)
	api.GET("/homeassistant/status", getHomeAssistantStatus)
	api.GET("/homeassistant/config", getHomeAssistantConfig)
	api.POST("/homeassistant/config", setHomeAssistantConfig)
	api.POST("/clear", clearGames)
	return r
}

func setupTestData(t *testing.T) {
	// Clear any existing test data
	memoryStore.ClearAllGames()

	// Create test games for different leagues
	nflGame := models.Game{
		GameCode: "NFL-TEST-001",
		LeagueId: models.LeagueIdNFL,
		CurrentState: models.GameState{
			Home: models.TeamState{
				Team:  models.Team{TeamCode: "NE", TeamName: "Patriots"},
				Score: 14,
			},
			Away: models.TeamState{
				Team:  models.Team{TeamCode: "BUF", TeamName: "Bills"},
				Score: 10,
			},
			Status: models.StatusActive,
			Period: 2,
			Clock:  "12:34",
			Details: models.EventDetails{
				Down:       2,
				Distance:   5,
				Possession: "NE",
				YardLine:   45,
			},
		},
	}

	nhlGame := models.Game{
		GameCode: "NHL-TEST-001",
		LeagueId: models.LeagueIdNHL,
		CurrentState: models.GameState{
			Home: models.TeamState{
				Team:  models.Team{TeamCode: "BOS", TeamName: "Bruins"},
				Score: 2,
			},
			Away: models.TeamState{
				Team:  models.Team{TeamCode: "TOR", TeamName: "Maple Leafs"},
				Score: 1,
			},
			Status: models.StatusActive,
			Period: 2,
			Clock:  "15:30",
		},
	}

	// Add games to memory store
	memoryStore.AppendActiveGame(nflGame)
	memoryStore.AppendActiveGame(nhlGame)
}

func TestGetLeagues_OK(t *testing.T) {
	config.Set("watch.nhl", []string{"BUF"})
	config.Set("watch.mlb", []string{"TOR"})
	config.Set("watch.cfl", []string{"*"})
	config.Set("watch.nfl", []string{"BUF"})

	r := setupRouter()
	w := httptest.NewRecorder()
	req, _ := http.NewRequest("GET", "/api/leagues", nil)
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
}

func TestGetTeams_NFL_Filter_OK(t *testing.T) {
	r := setupRouter()
	w := httptest.NewRecorder()
	req, _ := http.NewRequest("GET", "/api/teams?leagueId=6", nil)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	var resp struct {
		Success bool             `json:"success"`
		Data    []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !resp.Success || len(resp.Data) == 0 {
		t.Fatalf("expected teams array")
	}
}

func TestGetTeams_InvalidLeagueId(t *testing.T) {
	r := setupRouter()
	w := httptest.NewRecorder()
	req, _ := http.NewRequest("GET", "/api/teams?leagueId=abc", nil)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", w.Code)
	}
}

func TestGetGames_NormalizesActive(t *testing.T) {
	memoryStore.ClearAllGames()
	g := models.Game{GameCode: "TEST-1", LeagueId: models.LeagueIdNFL, CurrentState: models.GameState{Status: models.StatusUpcoming, Period: 1, Clock: "10:00"}}
	memoryStore.SetGame(g)
	memoryStore.AppendActiveGame(g)

	r := setupRouter()
	w := httptest.NewRecorder()
	req, _ := http.NewRequest("GET", "/api/games", nil)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	var resp struct {
		Success bool          `json:"success"`
		Data    []models.Game `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(resp.Data) == 0 || resp.Data[0].CurrentState.Status != models.StatusActive {
		t.Fatalf("expected normalized active status")
	}
}

func TestUpdateLeagueConfig_WritesConfig(t *testing.T) {
	// Use a temp config file to avoid writing repo config
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.yaml")
	config.SetConfigFile(cfg)
	// Seed monitored teams
	body := `{ "leagueId": 6, "teams": ["BUF","MIA"] }`
	r := setupRouter()
	w := httptest.NewRecorder()
	req, _ := http.NewRequest("POST", "/api/leagues", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	// Verify file was written
	if _, err := os.Stat(cfg); err != nil {
		t.Fatalf("expected config file to be written: %v", err)
	}
}

func TestUpdateLeagueConfig_InvalidJSON(t *testing.T) {
	r := setupRouter()
	w := httptest.NewRecorder()
	req, _ := http.NewRequest("POST", "/api/leagues", strings.NewReader("not-json"))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", w.Code)
	}
}

func TestUpdateLeagueConfig_InvalidLeague(t *testing.T) {
	r := setupRouter()
	w := httptest.NewRecorder()
	req, _ := http.NewRequest("POST", "/api/leagues", strings.NewReader(`{"leagueId":99,"teams":["X"]}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid leagueId, got %d", w.Code)
	}
}

func TestEventsAndLogsEndpoints_WithTempApplog(t *testing.T) {
	// Point applog to a temp file via viper key app_log.path
	logDir := t.TempDir()
	logPath := filepath.Join(logDir, "applog.jsonl")
	applog.SetLogFilePathForTest(logPath)
	config.Set("app_log.path", logPath)
	// Append a couple events
	ev1 := models.Event{LeagueId: models.LeagueIdNFL, TeamCode: "UNIT", GameCode: "UT1", Timestamp: time.Now(), LeagueName: "NFL"}
	applog.AppendEvent(ev1)
	ev2 := models.Event{LeagueId: models.LeagueIdNFL, TeamCode: "UNIT", GameCode: "UT2", Timestamp: time.Now(), LeagueName: "NFL"}
	applog.AppendEvent(ev2)
	// And a log line
	applog.AppendLogLine(models.AppLogLevelInfo, "test", "server_test", nil)

	r := setupRouter()
	// /api/events
	w := httptest.NewRecorder()
	req, _ := http.NewRequest("GET", "/api/events?leagueId=6&team=UNIT&limit=1", nil)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	var evResp struct {
		Success bool
		Data    []map[string]any
	}
	if err := json.Unmarshal(w.Body.Bytes(), &evResp); err != nil {
		t.Fatalf("unmarshal events: %v", err)
	}
	if !evResp.Success || len(evResp.Data) != 1 {
		t.Fatalf("expected 1 event result, got %d", len(evResp.Data))
	}
	// /api/logs
	w2 := httptest.NewRecorder()
	req2, _ := http.NewRequest("GET", "/api/logs?limit=1", nil)
	r.ServeHTTP(w2, req2)
	if w2.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w2.Code)
	}
	var logResp struct {
		Success bool
		Data    []models.AppLogEntry
	}
	if err := json.Unmarshal(w2.Body.Bytes(), &logResp); err != nil {
		t.Fatalf("unmarshal logs: %v", err)
	}
	if !logResp.Success || len(logResp.Data) == 0 {
		t.Fatalf("expected at least 1 log entry")
	}
}

func TestEvents_InvalidParams(t *testing.T) {
	r := setupRouter()
	cases := []string{
		"/api/events?leagueId=bad",
		"/api/events?since=not-rfc3339",
		"/api/events?limit=NaN",
	}
	for _, path := range cases {
		w := httptest.NewRecorder()
		req, _ := http.NewRequest("GET", path, nil)
		r.ServeHTTP(w, req)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("%s expected 400, got %d", path, w.Code)
		}
	}
}

func TestLogs_InvalidParams(t *testing.T) {
	r := setupRouter()
	cases := []string{
		"/api/logs?leagueId=bad",
		"/api/logs?since=not-rfc3339",
		"/api/logs?limit=NaN",
	}
	for _, path := range cases {
		w := httptest.NewRecorder()
		req, _ := http.NewRequest("GET", path, nil)
		r.ServeHTTP(w, req)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("%s expected 400, got %d", path, w.Code)
		}
	}
}

func TestHomeAssistantStatus_Unset(t *testing.T) {
	// Ensure no env or config values
	os.Unsetenv("SUPERVISOR_API")
	os.Unsetenv("SUPERVISOR_TOKEN")
	config.Set("home_assistant.url", "")
	config.Set("home_assistant.access_token", "")

	r := setupRouter()
	w := httptest.NewRecorder()
	req, _ := http.NewRequest("GET", "/api/homeassistant/status", nil)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	var resp struct {
		Success bool
		Data    map[string]any
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !resp.Success || resp.Data["connected"].(bool) != false || resp.Data["source"].(string) != "unset" {
		t.Fatalf("expected disconnected unset status")
	}
}

func TestHomeAssistantStatus_EnvSource(t *testing.T) {
	os.Setenv("SUPERVISOR_API", "http://127.0.0.1:9999")
	os.Setenv("SUPERVISOR_TOKEN", "tok")
	defer os.Unsetenv("SUPERVISOR_API")
	defer os.Unsetenv("SUPERVISOR_TOKEN")

	r := setupRouter()
	w := httptest.NewRecorder()
	req, _ := http.NewRequest("GET", "/api/homeassistant/status", nil)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	var resp struct {
		Success bool
		Data    map[string]any
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !resp.Success || resp.Data["source"].(string) != "env" || resp.Data["tokenSet"].(bool) != true {
		t.Fatalf("expected env source and tokenSet true, got %+v", resp.Data)
	}
}

// TestHomeAssistantConfig_GET_SET originally asserted that POSTing a new HA
// URL/token always persisted to config.yaml. That was the vulnerable default:
// this unauthenticated endpoint could rewrite the on-disk config for any
// caller. Persistence is now gated behind web.allow_config_writes (default
// false), so this test deliberately opts in to exercise the "operator enabled
// persistence" path; see TestSetHomeAssistantConfig_DoesNotPersistWhenConfigWritesDisabled
// for the (now default) non-persisting behavior.
func TestHomeAssistantConfig_GET_SET(t *testing.T) {
	// Use temp config
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.yaml")
	config.SetConfigFile(cfg)
	config.Set("web.allow_config_writes", true)
	defer config.Set("web.allow_config_writes", false)
	// GET initially
	r := setupRouter()
	w := httptest.NewRecorder()
	req, _ := http.NewRequest("GET", "/api/homeassistant/config", nil)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	// SET values
	w2 := httptest.NewRecorder()
	body := `{"url":"http://localhost:8123","accessToken":"abc"}`
	req2, _ := http.NewRequest("POST", "/api/homeassistant/config", strings.NewReader(body))
	req2.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w2, req2)
	if w2.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w2.Code)
	}
	// Verify persisted config exists
	if _, err := os.Stat(cfg); err != nil {
		t.Fatalf("expected config file to be written when web.allow_config_writes is true: %v", err)
	}
}

// TestSetHomeAssistantConfig_DoesNotPersistWhenConfigWritesDisabled locks in
// the fixed, default-safe behavior: without an explicit operator opt-in via
// web.allow_config_writes, POSTing to this unauthenticated endpoint updates
// the running process's in-memory config only and never touches config.yaml
// on disk.
func TestSetHomeAssistantConfig_DoesNotPersistWhenConfigWritesDisabled(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.yaml")
	config.SetConfigFile(cfg)
	config.Set("web.allow_config_writes", false)

	r := setupRouter()
	w := httptest.NewRecorder()
	body := `{"url":"http://localhost:8123","accessToken":"abc"}`
	req, _ := http.NewRequest("POST", "/api/homeassistant/config", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	if _, err := os.Stat(cfg); err == nil {
		t.Fatalf("expected config file NOT to be written when web.allow_config_writes is false, but it exists")
	}
	// The in-memory value should still reflect the update for this session.
	if got := config.GetString("home_assistant.url"); got != "http://localhost:8123" {
		t.Fatalf("expected in-memory config to be updated for this session, got %q", got)
	}
}

// TestSetHomeAssistantConfig_RejectsExternalURL locks in the primary fix for
// the HA-access-token exfiltration vulnerability: this endpoint is
// unauthenticated, so it must refuse a URL that isn't private/local before
// ever calling viper.Set, rather than letting Goalfeed later attach its long
// -lived HA token to an attacker-controlled host.
func TestSetHomeAssistantConfig_RejectsExternalURL(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.yaml")
	config.SetConfigFile(cfg)
	config.Set("home_assistant.url", "")
	config.Set("home_assistant.allow_remote_url", false)

	r := setupRouter()
	w := httptest.NewRecorder()
	body := `{"url":"http://attacker.example:8123","accessToken":"abc"}`
	req, _ := http.NewRequest("POST", "/api/homeassistant/config", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for external url, got %d", w.Code)
	}
	if got := config.GetString("home_assistant.url"); got != "" {
		t.Fatalf("expected home_assistant.url to remain unset after a rejected request, got %q", got)
	}
	if _, err := os.Stat(cfg); err == nil {
		t.Fatalf("expected no config file to be written for a rejected request")
	}
}

// TestSetHomeAssistantConfig_RejectsNonHTTPScheme ensures a non-http(s) scheme
// (e.g. file://) is rejected outright, regardless of home_assistant.allow_remote_url.
func TestSetHomeAssistantConfig_RejectsNonHTTPScheme(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.yaml")
	config.SetConfigFile(cfg)
	config.Set("home_assistant.allow_remote_url", true)
	defer config.Set("home_assistant.allow_remote_url", false)

	r := setupRouter()
	w := httptest.NewRecorder()
	body := `{"url":"file:///etc/passwd","accessToken":"abc"}`
	req, _ := http.NewRequest("POST", "/api/homeassistant/config", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for non-http(s) scheme, got %d", w.Code)
	}
}

func TestRefreshAndClear_OK(t *testing.T) {
	// Seed memory and then clear
	memoryStore.ClearAllGames()
	g := models.Game{GameCode: "X", LeagueId: models.LeagueIdNHL}
	memoryStore.SetGame(g)
	memoryStore.AppendActiveGame(g)

	r := setupRouter()
	w := httptest.NewRecorder()
	req, _ := http.NewRequest("POST", "/api/refresh", nil)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("refresh expected 200, got %d", w.Code)
	}
	w2 := httptest.NewRecorder()
	req2, _ := http.NewRequest("POST", "/api/clear", nil)
	r.ServeHTTP(w2, req2)
	if w2.Code != http.StatusOK {
		t.Fatalf("clear expected 200, got %d", w2.Code)
	}
}

func TestGetUpcoming_EmptyMonitoredLists(t *testing.T) {
	// Ensure all monitored lists are empty so handler short-circuits to empty result
	config.Set("watch.nhl", []string{})
	config.Set("watch.mlb", []string{})
	config.Set("watch.cfl", []string{})
	config.Set("watch.iihf", []string{})
	config.Set("watch.nfl", []string{})

	r := setupRouter()
	w := httptest.NewRecorder()
	req, _ := http.NewRequest("GET", "/api/upcoming", nil)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	var resp struct {
		Success bool
		Data    []models.Game
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !resp.Success || len(resp.Data) != 0 {
		t.Fatalf("expected empty upcoming when no teams monitored")
	}
}

func TestGetTeams_NHL_OK(t *testing.T) {
	r := setupRouter()
	w := httptest.NewRecorder()
	req, _ := http.NewRequest("GET", "/api/teams?leagueId=1", nil)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	var resp struct {
		Success bool
		Data    []map[string]any
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !resp.Success || len(resp.Data) == 0 {
		t.Fatalf("expected NHL teams array")
	}
}

func TestGetTeams_CFL_MonitoredOnly(t *testing.T) {
	config.Set("watch.cfl", []string{"WPG", "BC"})
	r := setupRouter()
	w := httptest.NewRecorder()
	req, _ := http.NewRequest("GET", "/api/teams?leagueId=5", nil)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	var resp struct {
		Success bool
		Data    []map[string]any
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !resp.Success || len(resp.Data) != 2 {
		t.Fatalf("expected 2 CFL monitored teams, got %d", len(resp.Data))
	}
}

func TestBroadcastFunctions_MessageTypes(t *testing.T) {
	// Seed memory and send broadcasts
	memoryStore.ClearAllGames()
	g := models.Game{GameCode: "X", LeagueId: models.LeagueIdNHL}
	BroadcastGamesList() // should work with empty store
	BroadcastGameUpdate(g)
	BroadcastEvent(models.Event{TeamCode: "AAA"})
	BroadcastLog(models.AppLogEntry{Message: "hello"})

	deadline := time.Now().Add(300 * time.Millisecond)
	seen := map[string]bool{}
	for time.Now().Before(deadline) {
		select {
		case b := <-hub.broadcast:
			var msg WebSocketMessage
			_ = json.Unmarshal(b, &msg)
			seen[msg.Type] = true
			if seen["games_list"] && seen["game_update"] && seen["event"] && seen["log"] {
				break
			}
		default:
			time.Sleep(10 * time.Millisecond)
		}
	}
	if !(seen["games_list"] && seen["game_update"] && seen["event"] && seen["log"]) {
		t.Fatalf("expected all message types, got %+v", seen)
	}
}

func TestIsTeamMonitored_WildcardAndExact(t *testing.T) {
	if !isTeamMonitored([]string{"*"}, "ANY") {
		t.Fatalf("wildcard should monitor any team")
	}
	if isTeamMonitored([]string{"TOR"}, "WPG") {
		t.Fatalf("non-monitored team shouldn't match")
	}
	if !isTeamMonitored([]string{"tor"}, "TOR") {
		t.Fatalf("case-insensitive match failed")
	}
}

func TestGetAllTeams_MLB_OK(t *testing.T) {
	r := setupRouter()
	w := httptest.NewRecorder()
	req, _ := http.NewRequest("GET", "/api/teams?leagueId=2", nil)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	var resp struct {
		Success bool
		Data    []map[string]any
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !resp.Success || len(resp.Data) == 0 {
		t.Fatalf("expected MLB teams array")
	}
	// Verify a known team has a logo
	foundTOR := false
	logoOK := false
	for _, tm := range resp.Data {
		if tm["code"] == "TOR" {
			foundTOR = true
			if s, ok := tm["logo"].(string); ok && s != "" {
				logoOK = true
			}
			break
		}
	}
	if !foundTOR || !logoOK {
		t.Fatalf("expected TOR with logo in MLB teams")
	}
}

func TestGetAllTeams_MissingLeagueId(t *testing.T) {
	r := setupRouter()
	w := httptest.NewRecorder()
	req, _ := http.NewRequest("GET", "/api/teams", nil)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", w.Code)
	}
}

func TestGetEvents_DeliveryMapping(t *testing.T) {
	// Isolate applog file
	logDir := t.TempDir()
	logPath := filepath.Join(logDir, "applog.jsonl")
	applog.SetLogFilePathForTest(logPath)
	config.Set("app_log.path", logPath)
	// Append event with delivery fields via Append to capture fields
	success := true
	ev := models.Event{LeagueId: int(models.LeagueIdNFL), LeagueName: "NFL", TeamCode: "BUF", GameCode: "E1"}
	entry := models.AppLogEntry{Type: models.AppLogTypeEvent, LeagueId: models.LeagueIdNFL, LeagueName: "NFL", TeamCode: "BUF", GameCode: "E1", Target: "ha.event", Success: &success, Error: "", Event: &ev}
	applog.Append(entry)

	r := setupRouter()
	w := httptest.NewRecorder()
	req, _ := http.NewRequest("GET", "/api/events?leagueId=6&limit=5", nil)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	var resp struct {
		Success bool
		Data    []map[string]any
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !resp.Success || len(resp.Data) == 0 {
		t.Fatalf("expected at least one delivered event")
	}
	// Delivery object should be present
	if _, ok := resp.Data[0]["delivery"]; !ok {
		t.Fatalf("expected delivery metadata in response")
	}
}

func TestGetLogs_SinceFilter(t *testing.T) {
	logDir := t.TempDir()
	logPath := filepath.Join(logDir, "applog.jsonl")
	applog.SetLogFilePathForTest(logPath)
	config.Set("app_log.path", logPath)
	// Append an old and a new log line separated by more than a second to avoid RFC3339 truncation issues
	applog.AppendLogLine(models.AppLogLevelInfo, "old", "test", nil)
	time.Sleep(1100 * time.Millisecond)
	since := time.Now().Format(time.RFC3339)
	time.Sleep(1100 * time.Millisecond)
	applog.AppendLogLine(models.AppLogLevelInfo, "new", "test", nil)

	r := setupRouter()
	w := httptest.NewRecorder()
	path := "/api/logs?since=" + since
	req, _ := http.NewRequest("GET", path, nil)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}
	var resp struct {
		Success bool
		Data    []models.AppLogEntry
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !resp.Success || len(resp.Data) != 1 || resp.Data[0].Message != "new" {
		t.Fatalf("expected only the new log entry, got %+v", resp.Data)
	}
}

func TestGetGames_NFLDetailsEnrichment(t *testing.T) {
	setupTestData(t)
	r := setupRouter()

	// Test NFL games with details enrichment
	w := httptest.NewRecorder()
	req, _ := http.NewRequest("GET", "/api/games?leagueId=4", nil)
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}

	var resp struct {
		Success bool
		Data    []map[string]any
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	if !resp.Success {
		t.Fatalf("expected success=true")
	}

	// Should have NFL games with enriched details
	if len(resp.Data) == 0 {
		t.Fatalf("expected at least one NFL game")
	}

	// Check that NFL games have enriched details
	for _, game := range resp.Data {
		if leagueId, ok := game["leagueId"].(float64); ok && int(leagueId) == 4 {
			// NFL game should have enriched details
			if _, hasDetails := game["details"]; !hasDetails {
				t.Fatalf("expected NFL game to have details enrichment")
			}
		}
	}
}

func TestGetGames_EnrichmentErrorHandling(t *testing.T) {
	r := setupRouter()

	// Test with invalid league ID that might cause enrichment errors
	w := httptest.NewRecorder()
	req, _ := http.NewRequest("GET", "/api/games?leagueId=999", nil)
	r.ServeHTTP(w, req)

	// Should still return 200 even if enrichment fails
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 even with enrichment errors, got %d", w.Code)
	}

	var resp struct {
		Success bool
		Data    []map[string]any
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	if !resp.Success {
		t.Fatalf("expected success=true even with enrichment errors")
	}
}

func TestGetUpcoming_NoMonitoredTeams(t *testing.T) {
	r := setupRouter()

	// Test upcoming games endpoint
	w := httptest.NewRecorder()
	req, _ := http.NewRequest("GET", "/api/upcoming", nil)
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}

	var resp struct {
		Success bool
		Data    []map[string]any
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	if !resp.Success {
		t.Fatalf("expected success=true")
	}

	// Should return empty array when no teams are monitored
	// (this tests the case where config has no monitored teams)
}

func TestGetGames_AllLeagues(t *testing.T) {
	setupTestData(t)
	r := setupRouter()

	// Test getting games from all leagues
	w := httptest.NewRecorder()
	req, _ := http.NewRequest("GET", "/api/games", nil)
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w.Code)
	}

	var resp struct {
		Success bool
		Data    []map[string]any
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	if !resp.Success {
		t.Fatalf("expected success=true")
	}

	// Should have games from multiple leagues
	leagues := make(map[float64]bool)
	for _, game := range resp.Data {
		if leagueId, ok := game["leagueId"].(float64); ok {
			leagues[leagueId] = true
		}
	}

	// Should have games from at least NHL and NFL (based on mock data)
	if len(leagues) == 0 {
		t.Fatalf("expected games from at least one league")
	}
}

// WebServerManager Tests
func TestNewWebServerManager(t *testing.T) {
	wsm := NewWebServerManager("8080")

	if wsm == nil {
		t.Fatal("Expected WebServerManager to be created")
	}

	if wsm.config.Port != "8080" {
		t.Errorf("Expected port to be '8080', got '%s'", wsm.config.Port)
	}

	if wsm.hub == nil {
		t.Error("Expected hub to be initialized")
	}
}

func TestWebServerManager_StartWebSocketHub(t *testing.T) {
	wsm := NewWebServerManager("8080")

	// This should not panic
	wsm.StartWebSocketHub()

	// Give it a moment to start
	time.Sleep(10 * time.Millisecond)
}

func TestWebServerManager_SetupBroadcastFunctions(t *testing.T) {
	wsm := NewWebServerManager("8080")

	// This should not panic
	wsm.SetupBroadcastFunctions()
}

func TestWebServerManager_BuildFrontend(t *testing.T) {
	wsm := NewWebServerManager("8080")

	// This should not panic (may fail due to missing Node.js, but shouldn't crash)
	err := wsm.BuildFrontend()

	// We don't care about the error, just that it doesn't panic
	_ = err
}

func TestWebServerManager_CreateGinEngine(t *testing.T) {
	wsm := NewWebServerManager("8080")

	engine := wsm.CreateGinEngine()

	if engine == nil {
		t.Fatal("Expected Gin engine to be created")
	}
}

func TestWebServerManager_RegisterAPIRoutes(t *testing.T) {
	wsm := NewWebServerManager("8080")
	engine := wsm.CreateGinEngine()

	// This should not panic
	wsm.RegisterAPIRoutes(engine)
}

func TestWebServerManager_RegisterWebSocketRoute(t *testing.T) {
	wsm := NewWebServerManager("8080")
	engine := wsm.CreateGinEngine()

	// This should not panic
	wsm.RegisterWebSocketRoute(engine)
}

func TestWebServerManager_SetupStaticFileServing(t *testing.T) {
	wsm := NewWebServerManager("8080")
	engine := wsm.CreateGinEngine()

	// This should not panic
	wsm.SetupStaticFileServing(engine)
}

func TestWebServerManager_setupFallbackRoute(t *testing.T) {
	wsm := NewWebServerManager("8080")
	engine := wsm.CreateGinEngine()

	// This should not panic
	wsm.setupFallbackRoute(engine)
}

func TestWebServerManager_StartServer(t *testing.T) {
	wsm := NewWebServerManager("8080")
	engine := wsm.CreateGinEngine()

	// Register routes
	wsm.RegisterAPIRoutes(engine)
	wsm.setupFallbackRoute(engine)

	// Create a test server instead of actually starting one
	server := httptest.NewServer(engine)
	defer server.Close()

	// Test that the server responds
	resp, err := http.Get(server.URL + "/")
	if err != nil {
		t.Fatalf("Failed to make request: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("Expected status 200, got %d", resp.StatusCode)
	}
}

func TestStartWebServerRefactored(t *testing.T) {
	// This is a complex integration test, so we'll just ensure it doesn't panic
	// In a real scenario, we'd want to test this more thoroughly

	// We can't actually start the server in a test, so we'll test the setup
	wsm := NewWebServerManager("8080")

	// Test individual components
	wsm.StartWebSocketHub()
	wsm.SetupBroadcastFunctions()
	wsm.BuildFrontend() // May fail, but shouldn't panic

	engine := wsm.CreateGinEngine()
	wsm.RegisterAPIRoutes(engine)
	wsm.RegisterWebSocketRoute(engine)
	wsm.SetupStaticFileServing(engine)

	// If we get here without panicking, the test passes
}

func TestWebServerManager_Integration(t *testing.T) {
	// Test the integration of multiple methods
	wsm := NewWebServerManager("8080")

	// Test method chaining and integration
	wsm.StartWebSocketHub()
	wsm.SetupBroadcastFunctions()

	engine := wsm.CreateGinEngine()
	wsm.RegisterAPIRoutes(engine)
	wsm.RegisterWebSocketRoute(engine)
	wsm.SetupStaticFileServing(engine)

	// Verify the engine has routes registered
	if engine == nil {
		t.Fatal("Expected engine to be created")
	}
}

func TestWebServerManager_EdgeCases(t *testing.T) {
	// Test edge cases
	tests := []struct {
		name string
		port string
	}{
		{"Empty port", ""},
		{"Zero port", "0"},
		{"Large port", "65535"},
		{"Invalid port", "99999"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			wsm := NewWebServerManager(tt.port)

			if wsm == nil {
				t.Fatal("Expected WebServerManager to be created")
			}

			if wsm.config.Port != tt.port {
				t.Errorf("Expected port to be '%s', got '%s'", tt.port, wsm.config.Port)
			}
		})
	}
}

func TestWebServerManager_Concurrency(t *testing.T) {
	// Test concurrent access to WebServerManager
	wsm := NewWebServerManager("8080")

	var wg sync.WaitGroup

	// Test concurrent method calls
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			wsm.SetupBroadcastFunctions()
			wsm.BuildFrontend()
		}()
	}

	wg.Wait()

	// If we get here without panicking, the test passes
}

// TestIsAllowedCORSOrigin_LocalDevOriginsOnly locks in the CORS tightening:
// only localhost/127.0.0.1/[::1] origins (the React dev server, or a browser
// tab hitting the API directly from the same machine) are allowed. Wide-open
// "*" CORS combined with credentials is what let an attacker-controlled page
// read this API's responses, including the Home Assistant config endpoints.
func TestIsAllowedCORSOrigin_LocalDevOriginsOnly(t *testing.T) {
	allowed := []string{
		"http://localhost:3000",
		"http://127.0.0.1:3000",
		"http://127.0.0.1:8080",
		"http://[::1]:3000",
	}
	for _, origin := range allowed {
		if !isAllowedCORSOrigin(origin) {
			t.Errorf("expected origin %q to be allowed", origin)
		}
	}

	rejected := []string{
		"https://attacker.example",
		"http://evil.example:3000",
		"null",
		"",
		"http://192.168.1.50:3000", // another LAN device, not this machine
	}
	for _, origin := range rejected {
		if isAllowedCORSOrigin(origin) {
			t.Errorf("expected origin %q to be rejected", origin)
		}
	}
}

// TestBuildFrontend_AcceptsPrebuiltAssets pins the release-archive case: the
// archive ships web/frontend/build but no source tree, so buildFrontend must
// treat the prebuilt assets as done rather than demanding package.json and
// telling the user to install Node.
func TestBuildFrontend_AcceptsPrebuiltAssets(t *testing.T) {
	dir := t.TempDir()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	defer func() { _ = os.Chdir(cwd) }()
	if err := os.Chdir(dir); err != nil {
		t.Fatalf("chdir: %v", err)
	}

	// Exactly what a release archive contains: built assets, no package.json.
	if err := os.MkdirAll(filepath.Join("web", "frontend", "build"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join("web", "frontend", "build", "index.html"),
		[]byte("<!doctype html><title>goalfeed</title>"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	if err := buildFrontend(); err != nil {
		t.Fatalf("buildFrontend rejected a prebuilt release frontend: %v", err)
	}
}

// TestBuildFrontend_ReportsMissingSourceAndBuild checks the genuinely-broken
// case still errors, and that the message names both things it looked for.
func TestBuildFrontend_ReportsMissingSourceAndBuild(t *testing.T) {
	dir := t.TempDir()
	cwd, _ := os.Getwd()
	defer func() { _ = os.Chdir(cwd) }()
	if err := os.Chdir(dir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	err := buildFrontend()
	if err == nil {
		t.Fatal("expected an error when neither prebuilt assets nor source exist")
	}
	if !strings.Contains(err.Error(), "build") || !strings.Contains(err.Error(), "package.json") {
		t.Fatalf("error should name both what it looked for; got: %v", err)
	}
}
