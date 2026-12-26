// @title           Goalfeed API
// @version         1.0
// @description     Real-time sports monitoring API for NHL, MLB, NFL, CFL, and IIHF games.
// @description     Provides game state, events, and team management for Home Assistant integration and web consumers.
// @termsOfService  http://swagger.io/terms/

// @contact.name   API Support
// @contact.url    https://github.com/yourusername/goalfeed/issues

// @license.name  MIT
// @license.url   https://opensource.org/licenses/MIT

// @host      localhost:8080
// @BasePath  /api

// @schemes   http https

package webApi

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	cflClients "goalfeed/clients/leagues/cfl"
	mlbClients "goalfeed/clients/leagues/mlb"
	nflClients "goalfeed/clients/leagues/nfl"
	nhlClients "goalfeed/clients/leagues/nhl"
	"goalfeed/config"
	"goalfeed/models"
	"goalfeed/services/leagues"
	cflServices "goalfeed/services/leagues/cfl"
	iihfServices "goalfeed/services/leagues/iihf"
	mlbServices "goalfeed/services/leagues/mlb"
	nflServices "goalfeed/services/leagues/nfl"
	nhlServices "goalfeed/services/leagues/nhl"
	"goalfeed/targets/applog"
	"goalfeed/targets/homeassistant"
	"goalfeed/targets/memoryStore"
	"goalfeed/targets/notify"
	"goalfeed/utils"

	"github.com/gin-contrib/cors"
	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	swaggerFiles "github.com/swaggo/files"
	ginSwagger "github.com/swaggo/gin-swagger"

	_ "goalfeed/docs" // Swagger documentation
)

var upgrader = websocket.Upgrader{
	CheckOrigin: func(r *http.Request) bool {
		return true // Allow all origins for single-server mode
	},
}

var once sync.Once

type WebSocketHub struct {
	clients    map[*websocket.Conn]bool
	broadcast  chan []byte
	register   chan *websocket.Conn
	unregister chan *websocket.Conn
}

var hub = &WebSocketHub{
	clients:    make(map[*websocket.Conn]bool),
	broadcast:  make(chan []byte, 1024),
	register:   make(chan *websocket.Conn),
	unregister: make(chan *websocket.Conn),
}

func (h *WebSocketHub) run() {
	for {
		select {
		case conn := <-h.register:
			h.clients[conn] = true
			// Send initial games list
			games := normalizeGamesData(memoryStore.GetAllGames())
			message := WebSocketMessage{
				Type: "games_list",
				Data: games,
			}
			if data, err := json.Marshal(message); err == nil {
				conn.WriteMessage(websocket.TextMessage, data)
			}
		case conn := <-h.unregister:
			if _, ok := h.clients[conn]; ok {
				delete(h.clients, conn)
				conn.Close()
			}
		case message := <-h.broadcast:
			for conn := range h.clients {
				err := conn.WriteMessage(websocket.TextMessage, message)
				if err != nil {
					delete(h.clients, conn)
					conn.Close()
				}
			}
		}
	}
}

type WebSocketMessage struct {
	Type string      `json:"type"`
	Data interface{} `json:"data"`
}

type ApiResponse struct {
	Success bool        `json:"success"`
	Data    interface{} `json:"data"`
	Message string      `json:"message,omitempty"`
}

// WebServerConfig holds configuration for the web server
type WebServerConfig struct {
	Port string
}

// WebServerManager handles the complex logic of setting up and running the web server
type WebServerManager struct {
	config WebServerConfig
	hub    *WebSocketHub
}

// NewWebServerManager creates a new WebServerManager instance
func NewWebServerManager(port string) *WebServerManager {
	return &WebServerManager{
		config: WebServerConfig{Port: port},
		hub:    hub,
	}
}

// StartWebSocketHub starts the WebSocket hub
func (wsm *WebServerManager) StartWebSocketHub() {
	go wsm.hub.run()
}

// SetupBroadcastFunctions exposes broadcast functions for other packages
func (wsm *WebServerManager) SetupBroadcastFunctions() {
	// Use sync.Once to ensure these are only set once
	once.Do(func() {
		notify.BroadcastGame = BroadcastGameUpdate
		notify.BroadcastGamesList = BroadcastGamesList
		notify.BroadcastLog = BroadcastLog
	})
}

// BuildFrontend attempts to build the frontend
func (wsm *WebServerManager) BuildFrontend() error {
	return buildFrontend()
}

// CreateGinEngine creates and configures the Gin engine
func (wsm *WebServerManager) CreateGinEngine() *gin.Engine {
	r := gin.Default()

	// CORS configuration.
	//
	// Goalfeed's own web UI is served from this same origin, so it never needs
	// CORS at all. Home Assistant's ingress proxy also serves the API through
	// HA's own origin (the browser's requests go to HA's host, which the
	// supervisor proxies server-side), so ingress traffic is same-origin too
	// and never hits this check. What's left - and what isAllowedCORSOrigin
	// exists for - is local development (the React dev server, typically
	// http://localhost:3000) and any browser tab hitting this API directly
	// from the same machine. No credentials (cookies/auth headers) are needed
	// for any of that, and "allow any origin" plus credentials is both an
	// invalid combination per the CORS spec (browsers reject it) and, more to
	// the point, exactly what let an arbitrary web page read this API's
	// responses cross-origin - including the Home Assistant config endpoints.
	r.Use(cors.New(cors.Config{
		AllowOriginFunc:  isAllowedCORSOrigin,
		AllowMethods:     []string{"GET", "POST", "PUT", "DELETE", "OPTIONS"},
		AllowHeaders:     []string{"*"},
		ExposeHeaders:    []string{"*"},
		AllowCredentials: false,
	}))

	return r
}

// isAllowedCORSOrigin reports whether a browser Origin is permitted to make a
// cross-origin request to this API. It allows localhost/127.0.0.1/[::1] on
// any port (the React dev server and any local tooling), and rejects
// everything else - notably, it never allows "*"; wide-open CORS on an
// unauthenticated API is what let an attacker-controlled page read responses
// from the Home Assistant config endpoints in the first place.
func isAllowedCORSOrigin(origin string) bool {
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	switch u.Hostname() {
	case "localhost", "127.0.0.1", "::1":
		return true
	default:
		return false
	}
}

// RegisterAPIRoutes registers all API routes
func (wsm *WebServerManager) RegisterAPIRoutes(r *gin.Engine) {
	api := r.Group("/api")
	{
		api.GET("/games", getGames)
		api.GET("/games/history", getGamesByDate)
		api.GET("/upcoming", getUpcomingGames)
		api.GET("/leagues", getLeagues)
		api.POST("/leagues", updateLeagueConfig)
		api.POST("/refresh", refreshActiveGames)
		api.POST("/debug/nfl/add", addNFLGame)
		api.GET("/events", getEvents)
		api.GET("/logs", getLogs)
		api.GET("/teams", getAllTeams)
		// Home Assistant integration endpoints
		api.GET("/homeassistant/status", getHomeAssistantStatus)
		api.GET("/homeassistant/config", getHomeAssistantConfig)
		api.POST("/homeassistant/config", setHomeAssistantConfig)
		api.POST("/clear", clearGames)
	}

	// Swagger documentation
	r.GET("/swagger/*any", ginSwagger.WrapHandler(swaggerFiles.Handler))
}

// RegisterWebSocketRoute registers the WebSocket endpoint
func (wsm *WebServerManager) RegisterWebSocketRoute(r *gin.Engine) {
	r.GET("/ws", handleWebSocket)
}

// SetupStaticFileServing configures static file serving
func (wsm *WebServerManager) SetupStaticFileServing(r *gin.Engine) {
	frontendDir := "./web/frontend/build"
	if _, err := os.Stat(frontendDir); err == nil {
		r.Static("/static", filepath.Join(frontendDir, "static"))
		r.StaticFile("/", filepath.Join(frontendDir, "index.html"))
		r.NoRoute(func(c *gin.Context) {
			c.File(filepath.Join(frontendDir, "index.html"))
		})
	} else {
		wsm.setupFallbackRoute(r)
	}
}

// setupFallbackRoute sets up fallback routes when frontend is not available
func (wsm *WebServerManager) setupFallbackRoute(r *gin.Engine) {
	r.GET("/", func(c *gin.Context) {
		fallbackPath := filepath.Join("./web/frontend", "public", "fallback.html")
		if _, err := os.Stat(fallbackPath); err == nil {
			c.File(fallbackPath)
		} else {
			c.JSON(http.StatusOK, gin.H{
				"api":     "/api",
				"message": "Goalfeed API Server",
				"status":  "running",
				"ws":      "/ws",
				"note":    "Frontend not available. Install Node.js and npm to enable the web interface.",
			})
		}
	})
}

// StartServer starts the HTTP server
func (wsm *WebServerManager) StartServer(r *gin.Engine) {
	log.Printf("Starting web server on port %s", wsm.config.Port)
	r.Run(":" + wsm.config.Port)
}

// StartWebServerRefactored is the refactored version of StartWebServer
func StartWebServerRefactored(port string) {
	wsm := NewWebServerManager(port)

	// Start WebSocket hub
	wsm.StartWebSocketHub()

	// Setup broadcast functions
	wsm.SetupBroadcastFunctions()

	// Try to build frontend
	if err := wsm.BuildFrontend(); err != nil {
		log.Printf("Frontend build failed: %v", err)
		log.Println("Serving API-only mode. Install Node.js and npm to enable the web interface.")
	}

	// Create and configure Gin engine
	r := wsm.CreateGinEngine()

	// Register routes
	wsm.RegisterAPIRoutes(r)
	wsm.RegisterWebSocketRoute(r)
	wsm.SetupStaticFileServing(r)

	// Start server
	wsm.StartServer(r)
}

// normalizeGamesData ensures active games aren't marked as upcoming and persists changes
func normalizeGamesData(games []models.Game) []models.Game {
	for i := range games {
		if games[i].CurrentState.Status != models.StatusEnded {
			if games[i].CurrentState.Period > 0 || (games[i].CurrentState.Clock != "" && games[i].CurrentState.Clock != "TBD") {
				if games[i].CurrentState.Status != models.StatusActive {
					games[i].CurrentState.Status = models.StatusActive
					memoryStore.SetGame(games[i])
				}
			}
		}
	}
	return games
}

func BroadcastGameUpdate(game models.Game) {
	// Normalize single game before broadcasting
	if game.CurrentState.Status != models.StatusEnded {
		if game.CurrentState.Period > 0 || (game.CurrentState.Clock != "" && game.CurrentState.Clock != "TBD") {
			game.CurrentState.Status = models.StatusActive
			memoryStore.SetGame(game)
		}
	}
	if game.LeagueName == "" {
		game.LeagueName = leagueNameForID(game.LeagueId)
	}
	message := WebSocketMessage{
		Type: "game_update",
		Data: game,
	}
	if data, err := json.Marshal(message); err == nil {
		// Non-blocking broadcast; drop if no listeners to avoid test hangs
		select {
		case hub.broadcast <- data:
		default:
		}
	}
}

func BroadcastEvent(event models.Event) {
	message := WebSocketMessage{
		Type: "event",
		Data: event,
	}
	if data, err := json.Marshal(message); err == nil {
		// Non-blocking broadcast; drop if no listeners to avoid test hangs
		select {
		case hub.broadcast <- data:
		default:
		}
	}
}

func BroadcastGamesList() {
	games := normalizeGamesData(memoryStore.GetAllGames())
	enrichGamesWithLeagueName(games)
	message := WebSocketMessage{
		Type: "games_list",
		Data: games,
	}
	if data, err := json.Marshal(message); err == nil {
		// Non-blocking broadcast; drop if no listeners to avoid test hangs
		select {
		case hub.broadcast <- data:
		default:
		}
	}
}

func BroadcastLog(entry models.AppLogEntry) {
	message := WebSocketMessage{
		Type: "log",
		Data: entry,
	}
	if data, err := json.Marshal(message); err == nil {
		// Non-blocking broadcast; drop if no listeners to avoid test hangs
		select {
		case hub.broadcast <- data:
		default:
		}
	}
}

// Helper to check if a team is monitored given list (supports "*")
func isTeamMonitored(monitored []string, teamCode string) bool {
	for _, t := range monitored {
		if t == "*" || strings.EqualFold(t, teamCode) {
			return true
		}
	}
	return false
}

// Refresh active games based on current configuration
func refreshActiveGamesInternal() {
	// Placeholder implementation - this was refactored but the refactored version was removed
	// For now, just ensure no panic occurs
	log.Println("Refresh active games - placeholder implementation")
}

// refreshActiveGames godoc
// @Summary      Refresh active games
// @Description  Triggers a refresh of all active games from external APIs
// @Tags         games
// @Accept       json
// @Produce      json
// @Success      200  {object}  ApiResponse
// @Failure      500  {object}  ApiResponse
// @Router       /refresh [post]
func refreshActiveGames(c *gin.Context) {
	go refreshActiveGamesInternal()
	c.JSON(http.StatusOK, ApiResponse{Success: true, Message: "Refresh started"})
}

// addNFLGame godoc
// @Summary      Add NFL game (Debug)
// @Description  Force-adds an NFL game by ESPN event ID. Debug endpoint for testing.
// @Tags         debug
// @Accept       json
// @Produce      json
// @Param        event  query     string  true  "ESPN event ID"
// @Success      200    {object}  ApiResponse{data=models.Game}
// @Failure      400    {object}  ApiResponse
// @Failure      404    {object}  ApiResponse
// @Router       /debug/nfl/add [post]
func addNFLGame(c *gin.Context) {
	eventID := c.Query("event")
	if eventID == "" {
		c.JSON(http.StatusBadRequest, ApiResponse{Success: false, Message: "event parameter is required"})
		return
	}
	svc := nflServices.NFLService{Client: nflClients.NFLAPIClient{}}
	game := svc.GameFromScoreboard(eventID)
	if game.GameCode == "" {
		c.JSON(http.StatusNotFound, ApiResponse{Success: false, Message: "Could not fetch game from summary"})
		return
	}
	memoryStore.SetGame(game)
	memoryStore.AppendActiveGame(game)
	BroadcastGameUpdate(game)
	BroadcastGamesList()
	c.JSON(http.StatusOK, ApiResponse{Success: true, Data: game, Message: "NFL game added"})
}

func handleWebSocket(c *gin.Context) {
	conn, err := upgrader.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		log.Printf("WebSocket upgrade error: %v", err)
		return
	}
	defer conn.Close()

	hub.register <- conn
	defer func() { hub.unregister <- conn }()

	// Keep connection alive
	for {
		_, _, err := conn.ReadMessage()
		if err != nil {
			break
		}
	}
}

// leagueNameForID returns display name for a league ID so the UI can show e.g. "Olympic Women's Hockey"
func leagueNameForID(leagueId models.League) string {
	switch leagueId {
	case models.LeagueIdNHL:
		return "NHL"
	case models.LeagueIdMLB:
		return "MLB"
	case models.LeagueIdCFL:
		return "CFL"
	case models.LeagueIdIIHF:
		return "IIHF"
	case models.LeagueIdNFL:
		return "NFL"
	case models.LeagueIdOlympicMensHockey:
		return "Olympic Men's Hockey"
	case models.LeagueIdOlympicWomensHockey:
		return "Olympic Women's Hockey"
	default:
		return "Game"
	}
}

func enrichGamesWithLeagueName(games []models.Game) {
	for i := range games {
		if games[i].LeagueName == "" {
			games[i].LeagueName = leagueNameForID(games[i].LeagueId)
		}
	}
}

// getGames godoc
// @Summary      Get all active games
// @Description  Returns a list of all currently active games across all monitored leagues
// @Tags         games
// @Accept       json
// @Produce      json
// @Success      200  {object}  ApiResponse{data=[]models.Game}
// @Failure      500  {object}  ApiResponse
// @Router       /games [get]
func getGames(c *gin.Context) {
	games := normalizeGamesData(memoryStore.GetAllGames())
	enrichGamesWithLeagueName(games)
	// Enrich NFL games missing situation details
	for i := range games {
		g := &games[i]
		if g.LeagueId == models.LeagueIdNFL {
			// If any detail is missing, try to enrich from summary
			if g.CurrentState.Details.Down == 0 || g.CurrentState.Details.Distance == 0 || g.CurrentState.Details.Possession == "" || g.CurrentState.Details.YardLine == 0 {
				svc := nflServices.NFLService{Client: nflClients.NFLAPIClient{}}
				enriched := svc.GameFromScoreboard(g.GameCode)
				// Merge only missing fields
				if enriched.CurrentState.Details.Down > 0 && g.CurrentState.Details.Down == 0 {
					g.CurrentState.Details.Down = enriched.CurrentState.Details.Down
				}
				if enriched.CurrentState.Details.Distance > 0 && g.CurrentState.Details.Distance == 0 {
					g.CurrentState.Details.Distance = enriched.CurrentState.Details.Distance
				}
				if enriched.CurrentState.Details.Possession != "" && g.CurrentState.Details.Possession == "" {
					g.CurrentState.Details.Possession = enriched.CurrentState.Details.Possession
				}
				if enriched.CurrentState.Details.YardLine > 0 && g.CurrentState.Details.YardLine == 0 {
					g.CurrentState.Details.YardLine = enriched.CurrentState.Details.YardLine
				}
				// Apply halftime labeling if provided
				if enriched.CurrentState.PeriodType == "HALFTIME" {
					g.CurrentState.PeriodType = enriched.CurrentState.PeriodType
					g.CurrentState.Clock = enriched.CurrentState.Clock
				}
				memoryStore.SetGame(*g)
			}
		}
	}
	enrichGamesWithLeagueName(games)
	c.JSON(http.StatusOK, ApiResponse{
		Success: true,
		Data:    games,
	})
}

// getGamesByDate godoc
// @Summary      Get games by date
// @Description  Returns a list of completed and active games for a specific date (YYYY-MM-DD format)
// @Tags         games
// @Accept       json
// @Produce      json
// @Param        date  query     string  true  "Date in YYYY-MM-DD format"
// @Success      200   {object}  ApiResponse{data=[]models.Game}
// @Failure      400   {object}  ApiResponse
// @Failure      500   {object}  ApiResponse
// @Router       /games/history [get]
func getGamesByDate(c *gin.Context) {
	dateStr := c.Query("date")
	if dateStr == "" {
		c.JSON(http.StatusBadRequest, ApiResponse{
			Success: false,
			Message: "date parameter is required (format: YYYY-MM-DD)",
		})
		return
	}

	// Validate date format
	_, err := time.Parse("2006-01-02", dateStr)
	if err != nil {
		c.JSON(http.StatusBadRequest, ApiResponse{
			Success: false,
			Message: "Invalid date format. Use YYYY-MM-DD",
		})
		return
	}

	// Get all league services
	var allGames []models.Game

	// Define league configurations
	leagueConfigs := []struct {
		leagueId   models.League
		leagueName string
	}{
		{models.LeagueIdNHL, "nhl"},
		{models.LeagueIdMLB, "mlb"},
		{models.LeagueIdCFL, "cfl"},
		{models.LeagueIdIIHF, "iihf"},
		{models.LeagueIdNFL, "nfl"},
		{models.LeagueIdOlympicMensHockey, "olympic_men"},
		{models.LeagueIdOlympicWomensHockey, "olympic_women"},
	}

	for _, leagueConfig := range leagueConfigs {
		// Get monitored teams for this league
		monitoredTeams := config.GetStringSlice("watch." + leagueConfig.leagueName)
		if len(monitoredTeams) == 0 {
			continue
		}

		// Get the league service for this league
		var leagueService leagues.ILeagueService
		switch leagueConfig.leagueId {
		case models.LeagueIdNHL:
			leagueService = nhlServices.NHLService{Client: nhlClients.NHLApiClient{}}
		case models.LeagueIdMLB:
			leagueService = mlbServices.MLBService{Client: mlbClients.MLBApiClient{}}
		case models.LeagueIdCFL:
			leagueService = cflServices.CFLService{Client: cflClients.CFLApiClient{}}
		case models.LeagueIdIIHF:
			leagueService = iihfServices.Default()
		case models.LeagueIdNFL:
			leagueService = nflServices.NFLService{Client: nflClients.NFLAPIClient{}}
		default:
			continue
		}

		// Get games for this date
		gamesChan := make(chan []models.Game)
		go leagueService.GetGamesByDate(dateStr, gamesChan)
		games := <-gamesChan

		// Filter to only include games with monitored teams
		for _, game := range games {
			isMonitored := false
			for _, teamCode := range monitoredTeams {
				// Handle wildcard "*" to include all teams
				if teamCode == "*" {
					isMonitored = true
					break
				}
				if game.CurrentState.Away.Team.TeamCode == teamCode || game.CurrentState.Home.Team.TeamCode == teamCode {
					isMonitored = true
					break
				}
			}

			if isMonitored {
				allGames = append(allGames, game)
			}
		}
	}

	// Sort games by time
	sort.Slice(allGames, func(i, j int) bool {
		if allGames[i].GameDetails.GameDate.IsZero() || allGames[j].GameDetails.GameDate.IsZero() {
			return false
		}
		return allGames[i].GameDetails.GameDate.Before(allGames[j].GameDetails.GameDate)
	})

	c.JSON(http.StatusOK, ApiResponse{
		Success: true,
		Data:    allGames,
	})
}

// getUpcomingGames godoc
// @Summary      Get upcoming games
// @Description  Returns a list of upcoming games for monitored teams within the next 7 days
// @Tags         games
// @Accept       json
// @Produce      json
// @Success      200  {object}  ApiResponse{data=[]models.Game}
// @Failure      500  {object}  ApiResponse
// @Router       /upcoming [get]
func getUpcomingGames(c *gin.Context) {
	// Get all league services
	var allUpcomingGames []models.Game

	// Define league configurations
	leagueConfigs := []struct {
		leagueId   models.League
		leagueName string
	}{
		{models.LeagueIdNHL, "nhl"},
		{models.LeagueIdMLB, "mlb"},
		{models.LeagueIdCFL, "cfl"},
		{models.LeagueIdIIHF, "iihf"},
		{models.LeagueIdNFL, "nfl"},
		{models.LeagueIdOlympicMensHockey, "olympic_men"},
		{models.LeagueIdOlympicWomensHockey, "olympic_women"},
	}

	// Get timeframe filter (default to next 7 days)
	now := time.Now()
	oneWeekFromNow := now.AddDate(0, 0, 7)

	for _, leagueConfig := range leagueConfigs {
		// Get monitored teams for this league
		monitoredTeams := config.GetStringSlice("watch." + leagueConfig.leagueName)
		if len(monitoredTeams) == 0 {
			continue
		}

		// Get the league service for this league
		var leagueService leagues.ILeagueService
		switch leagueConfig.leagueId {
		case models.LeagueIdNHL:
			leagueService = nhlServices.NHLService{Client: nhlClients.NHLApiClient{}}
		case models.LeagueIdMLB:
			leagueService = mlbServices.MLBService{Client: mlbClients.MLBApiClient{}}
		case models.LeagueIdCFL:
			leagueService = cflServices.CFLService{Client: cflClients.CFLApiClient{}}
		case models.LeagueIdIIHF:
			leagueService = iihfServices.Default()
		case models.LeagueIdNFL:
			leagueService = nflServices.NFLService{Client: nflClients.NFLAPIClient{}}
		default:
			continue
		}

		// Get upcoming games for this league
		upcomingChan := make(chan []models.Game)
		go leagueService.GetUpcomingGames(upcomingChan)
		upcomingGames := <-upcomingChan

		// Filter to only include games with monitored teams and within timeframe
		for _, game := range upcomingGames {
			// Check if either team is being monitored
			isMonitored := false
			for _, teamCode := range monitoredTeams {
				// Handle wildcard "*" to include all teams
				if teamCode == "*" {
					isMonitored = true
					break
				}
				if game.CurrentState.Away.Team.TeamCode == teamCode || game.CurrentState.Home.Team.TeamCode == teamCode {
					isMonitored = true
					break
				}
			}

			// Check if game is within the next week
			isWithinTimeframe := true
			if !game.GameDetails.GameDate.IsZero() {
				isWithinTimeframe = game.GameDetails.GameDate.After(now) && game.GameDetails.GameDate.Before(oneWeekFromNow)
			}

			if isMonitored && isWithinTimeframe {
				allUpcomingGames = append(allUpcomingGames, game)
			}
		}
	}

	// Sort games by date
	sort.Slice(allUpcomingGames, func(i, j int) bool {
		if allUpcomingGames[i].GameDetails.GameDate.IsZero() || allUpcomingGames[j].GameDetails.GameDate.IsZero() {
			return false
		}
		return allUpcomingGames[i].GameDetails.GameDate.Before(allUpcomingGames[j].GameDetails.GameDate)
	})

	c.JSON(http.StatusOK, ApiResponse{
		Success: true,
		Data:    allUpcomingGames,
	})
}

// getLeagues godoc
// @Summary      Get league configurations
// @Description  Returns the list of all supported leagues and their monitored teams
// @Tags         leagues
// @Accept       json
// @Produce      json
// @Success      200  {object}  ApiResponse{data=[]object}
// @Failure      500  {object}  ApiResponse
// @Router       /leagues [get]
func getLeagues(c *gin.Context) {
	leagues := []map[string]interface{}{
		{"leagueId": 1, "leagueName": "NHL", "teams": config.GetStringSlice("watch.nhl")},
		{"leagueId": 2, "leagueName": "MLB", "teams": config.GetStringSlice("watch.mlb")},
		{"leagueId": 5, "leagueName": "CFL", "teams": config.GetStringSlice("watch.cfl")},
		{"leagueId": 6, "leagueName": "NFL", "teams": config.GetStringSlice("watch.nfl")},
		{"leagueId": 4, "leagueName": "IIHF", "teams": config.GetStringSlice("watch.iihf")},
		{"leagueId": 7, "leagueName": "Olympic Men's Hockey", "teams": config.GetStringSlice("watch.olympic_men")},
		{"leagueId": 8, "leagueName": "Olympic Women's Hockey", "teams": config.GetStringSlice("watch.olympic_women")},
	}
	c.JSON(http.StatusOK, ApiResponse{
		Success: true,
		Data:    leagues,
	})
}

// setConfig and writeConfig are the locked config helpers, named so they stay
// reachable inside updateLeagueConfig, whose request body is called config.
var (
	setConfig   = config.Set
	writeConfig = config.WriteConfig
)

// updateLeagueConfig godoc
// @Summary      Update league configuration
// @Description  Updates the list of monitored teams for a specific league
// @Tags         leagues
// @Accept       json
// @Produce      json
// @Param        body  body      object{leagueId=int,teams=[]string}  true  "League configuration"
// @Success      200   {object}  ApiResponse
// @Failure      400   {object}  ApiResponse
// @Failure      500   {object}  ApiResponse
// @Router       /leagues [post]
func updateLeagueConfig(c *gin.Context) {
	var config struct {
		LeagueId int      `json:"leagueId" example:"1"` // 1=NHL, 2=MLB, 4=IIHF, 5=CFL, 6=NFL, 7=Olympic Men's Hockey, 8=Olympic Women's Hockey
		Teams    []string `json:"teams" example:"TOR,MTL"`
	}
	if err := c.ShouldBindJSON(&config); err != nil {
		c.JSON(http.StatusBadRequest, ApiResponse{
			Success: false,
			Message: "Invalid JSON",
		})
		return
	}

	// Update the configuration based on league ID
	var leagueKey string
	switch config.LeagueId {
	case 1:
		leagueKey = "watch.nhl"
	case 2:
		leagueKey = "watch.mlb"
	case 5:
		leagueKey = "watch.cfl"
	case 4:
		leagueKey = "watch.iihf"
	case 6:
		leagueKey = "watch.nfl"
	case 7:
		leagueKey = "watch.olympic_men"
	case 8:
		leagueKey = "watch.olympic_women"
	default:
		c.JSON(http.StatusBadRequest, ApiResponse{
			Success: false,
			Message: "Invalid league ID",
		})
		return
	}

	// Update the viper configuration
	setConfig(leagueKey, config.Teams)

	// Write the configuration to file
	if err := writeConfig(); err != nil {
		log.Printf("Failed to write config: %v", err)
		c.JSON(http.StatusInternalServerError, ApiResponse{
			Success: false,
			Message: "Failed to save configuration",
		})
		return
	}

	// Trigger an immediate refresh in the background so active games are populated
	go refreshActiveGamesInternal()
	// Also publish baseline sensors for updated monitored teams
	go homeassistant.PublishBaselineForMonitoredTeams()

	c.JSON(http.StatusOK, ApiResponse{
		Success: true,
		Message: "Configuration updated successfully",
	})
}

// getEvents godoc
// @Summary      Get events
// @Description  Returns a filtered list of game events (goals, scores, etc.) with optional filters
// @Tags         events
// @Accept       json
// @Produce      json
// @Param        leagueId  query     int     false  "Filter by league ID (1=NHL, 2=MLB, 5=CFL, 6=NFL)"
// @Param        team      query     string  false  "Filter by team code"
// @Param        since     query     string  false  "Filter events since timestamp (RFC3339)"
// @Param        limit     query     int     false  "Maximum number of events to return (default: 50)"
// @Success      200       {object}  ApiResponse{data=[]object}
// @Failure      400       {object}  ApiResponse
// @Failure      500       {object}  ApiResponse
// @Router       /events [get]
func getEvents(c *gin.Context) {
	// Optional filters
	leagueIdStr := c.Query("leagueId")
	teamCode := c.Query("team")
	sinceStr := c.Query("since")
	limitStr := c.Query("limit")

	var leagueId int
	if leagueIdStr != "" {
		if _, err := fmt.Sscanf(leagueIdStr, "%d", &leagueId); err != nil {
			c.JSON(http.StatusBadRequest, ApiResponse{Success: false, Message: "Invalid leagueId"})
			return
		}
	}

	var since time.Time
	if sinceStr != "" {
		t, err := time.Parse(time.RFC3339, sinceStr)
		if err != nil {
			c.JSON(http.StatusBadRequest, ApiResponse{Success: false, Message: "Invalid since (RFC3339)"})
			return
		}
		since = t
	}

	limit := 50
	if limitStr != "" {
		if _, err := fmt.Sscanf(limitStr, "%d", &limit); err != nil {
			c.JSON(http.StatusBadRequest, ApiResponse{Success: false, Message: "Invalid limit"})
			return
		}
	}

	// Pull from applog and filter for event entries
	entries := applog.Query(leagueId, teamCode, since, limit*2)

	type Delivery struct {
		Target  string `json:"target,omitempty"`
		Success *bool  `json:"success,omitempty"`
		Error   string `json:"error,omitempty"`
	}
	type DeliveredEvent struct {
		models.Event
		Delivery *Delivery `json:"delivery,omitempty"`
	}

	var out []DeliveredEvent
	for i := range entries {
		e := entries[i]
		if strings.EqualFold(string(e.Type), "event") && e.Event != nil {
			var del *Delivery
			if e.Target != "" || e.Success != nil || e.Error != "" {
				del = &Delivery{Target: e.Target, Success: e.Success, Error: e.Error}
			}
			out = append(out, DeliveredEvent{Event: *e.Event, Delivery: del})
		}
		if len(out) >= limit {
			break
		}
	}

	c.JSON(http.StatusOK, ApiResponse{
		Success: true,
		Data:    out,
	})
}

// getLogs godoc
// @Summary      Get application logs
// @Description  Returns application logs with optional filters for debugging and monitoring
// @Tags         logs
// @Accept       json
// @Produce      json
// @Param        leagueId  query     int     false  "Filter by league ID"
// @Param        team      query     string  false  "Filter by team code"
// @Param        since     query     string  false  "Filter logs since timestamp (RFC3339)"
// @Param        limit     query     int     false  "Maximum number of log entries to return (0 = all)"
// @Success      200       {object}  ApiResponse{data=[]models.AppLogEntry}
// @Failure      400       {object}  ApiResponse
// @Failure      500       {object}  ApiResponse
// @Router       /logs [get]
func getLogs(c *gin.Context) {
	leagueIdStr := c.Query("leagueId")
	teamCode := c.Query("team")
	sinceStr := c.Query("since")
	limitStr := c.Query("limit")

	var leagueId int
	if leagueIdStr != "" {
		if _, err := fmt.Sscanf(leagueIdStr, "%d", &leagueId); err != nil {
			c.JSON(http.StatusBadRequest, ApiResponse{Success: false, Message: "Invalid leagueId"})
			return
		}
	}

	var since time.Time
	if sinceStr != "" {
		t, err := time.Parse(time.RFC3339, sinceStr)
		if err != nil {
			c.JSON(http.StatusBadRequest, ApiResponse{Success: false, Message: "Invalid since (RFC3339)"})
			return
		}
		since = t
	}

	limit := 0
	if limitStr != "" {
		if _, err := fmt.Sscanf(limitStr, "%d", &limit); err != nil {
			c.JSON(http.StatusBadRequest, ApiResponse{Success: false, Message: "Invalid limit"})
			return
		}
	}

	entries := applog.Query(leagueId, teamCode, since, limit)
	c.JSON(http.StatusOK, ApiResponse{
		Success: true,
		Data:    entries,
	})
}

// clearGames godoc
// @Summary      Clear all games
// @Description  Clears all games from the memory store. Useful for testing and resetting state.
// @Tags         games
// @Accept       json
// @Produce      json
// @Success      200  {object}  ApiResponse
// @Failure      500  {object}  ApiResponse
// @Router       /clear [post]
func clearGames(c *gin.Context) {
	memoryStore.ClearAllGames()
	c.JSON(http.StatusOK, ApiResponse{
		Success: true,
		Message: "All games cleared from memory store",
	})
}

// getAllTeams godoc
// @Summary      Get all teams for a league
// @Description  Returns a list of all teams for a specific league with logos and metadata
// @Tags         teams
// @Accept       json
// @Produce      json
// @Param        leagueId  query     int     true  "League ID (1=NHL, 2=MLB, 5=CFL, 6=NFL)"
// @Success      200       {object}  ApiResponse{data=[]object}
// @Failure      400       {object}  ApiResponse
// @Failure      500       {object}  ApiResponse
// @Router       /teams [get]
func getAllTeams(c *gin.Context) {
	leagueIdStr := c.Query("leagueId")
	if leagueIdStr == "" {
		c.JSON(http.StatusBadRequest, ApiResponse{
			Success: false,
			Message: "leagueId parameter is required",
		})
		return
	}

	var leagueId int
	if _, err := fmt.Sscanf(leagueIdStr, "%d", &leagueId); err != nil {
		c.JSON(http.StatusBadRequest, ApiResponse{
			Success: false,
			Message: "Invalid leagueId",
		})
		return
	}

	var teams []map[string]interface{}

	switch models.League(leagueId) {
	case models.LeagueIdNHL:
		// NHL teams with logos
		nhlTeams := []map[string]string{
			{"code": "ANA", "name": "Anaheim Ducks", "location": "Anaheim", "logo": "https://assets.nhle.com/logos/nhl/svg/ANA_light.svg"},
			{"code": "ARI", "name": "Arizona Coyotes", "location": "Arizona", "logo": "https://assets.nhle.com/logos/nhl/svg/ARI_light.svg"},
			{"code": "BOS", "name": "Boston Bruins", "location": "Boston", "logo": "https://assets.nhle.com/logos/nhl/svg/BOS_light.svg"},
			{"code": "BUF", "name": "Buffalo Sabres", "location": "Buffalo", "logo": "https://assets.nhle.com/logos/nhl/svg/BUF_light.svg"},
			{"code": "CGY", "name": "Calgary Flames", "location": "Calgary", "logo": "https://assets.nhle.com/logos/nhl/svg/CGY_light.svg"},
			{"code": "CAR", "name": "Carolina Hurricanes", "location": "Carolina", "logo": "https://assets.nhle.com/logos/nhl/svg/CAR_light.svg"},
			{"code": "CHI", "name": "Chicago Blackhawks", "location": "Chicago", "logo": "https://assets.nhle.com/logos/nhl/svg/CHI_light.svg"},
			{"code": "COL", "name": "Colorado Avalanche", "location": "Colorado", "logo": "https://assets.nhle.com/logos/nhl/svg/COL_light.svg"},
			{"code": "CBJ", "name": "Columbus Blue Jackets", "location": "Columbus", "logo": "https://assets.nhle.com/logos/nhl/svg/CBJ_light.svg"},
			{"code": "DAL", "name": "Dallas Stars", "location": "Dallas", "logo": "https://assets.nhle.com/logos/nhl/svg/DAL_light.svg"},
			{"code": "DET", "name": "Detroit Red Wings", "location": "Detroit", "logo": "https://assets.nhle.com/logos/nhl/svg/DET_light.svg"},
			{"code": "EDM", "name": "Edmonton Oilers", "location": "Edmonton", "logo": "https://assets.nhle.com/logos/nhl/svg/EDM_light.svg"},
			{"code": "FLA", "name": "Florida Panthers", "location": "Florida", "logo": "https://assets.nhle.com/logos/nhl/svg/FLA_light.svg"},
			{"code": "LAK", "name": "Los Angeles Kings", "location": "Los Angeles", "logo": "https://assets.nhle.com/logos/nhl/svg/LAK_light.svg"},
			{"code": "MIN", "name": "Minnesota Wild", "location": "Minnesota", "logo": "https://assets.nhle.com/logos/nhl/svg/MIN_light.svg"},
			{"code": "MTL", "name": "Montreal Canadiens", "location": "Montreal", "logo": "https://assets.nhle.com/logos/nhl/svg/MTL_light.svg"},
			{"code": "NSH", "name": "Nashville Predators", "location": "Nashville", "logo": "https://assets.nhle.com/logos/nhl/svg/NSH_light.svg"},
			{"code": "NJD", "name": "New Jersey Devils", "location": "New Jersey", "logo": "https://assets.nhle.com/logos/nhl/svg/NJD_light.svg"},
			{"code": "NYI", "name": "New York Islanders", "location": "New York", "logo": "https://assets.nhle.com/logos/nhl/svg/NYI_light.svg"},
			{"code": "NYR", "name": "New York Rangers", "location": "New York", "logo": "https://assets.nhle.com/logos/nhl/svg/NYR_light.svg"},
			{"code": "OTT", "name": "Ottawa Senators", "location": "Ottawa", "logo": "https://assets.nhle.com/logos/nhl/svg/OTT_light.svg"},
			{"code": "PHI", "name": "Philadelphia Flyers", "location": "Philadelphia", "logo": "https://assets.nhle.com/logos/nhl/svg/PHI_light.svg"},
			{"code": "PIT", "name": "Pittsburgh Penguins", "location": "Pittsburgh", "logo": "https://assets.nhle.com/logos/nhl/svg/PIT_light.svg"},
			{"code": "SJ", "name": "San Jose Sharks", "location": "San Jose", "logo": "https://assets.nhle.com/logos/nhl/svg/SJ_light.svg"},
			{"code": "SEA", "name": "Seattle Kraken", "location": "Seattle", "logo": "https://assets.nhle.com/logos/nhl/svg/SEA_light.svg"},
			{"code": "STL", "name": "St. Louis Blues", "location": "St. Louis", "logo": "https://assets.nhle.com/logos/nhl/svg/STL_light.svg"},
			{"code": "TB", "name": "Tampa Bay Lightning", "location": "Tampa Bay", "logo": "https://assets.nhle.com/logos/nhl/svg/TB_light.svg"},
			{"code": "TOR", "name": "Toronto Maple Leafs", "location": "Toronto", "logo": "https://assets.nhle.com/logos/nhl/svg/TOR_light.svg"},
			{"code": "VAN", "name": "Vancouver Canucks", "location": "Vancouver", "logo": "https://assets.nhle.com/logos/nhl/svg/VAN_light.svg"},
			{"code": "VGK", "name": "Vegas Golden Knights", "location": "Vegas", "logo": "https://assets.nhle.com/logos/nhl/svg/VGK_light.svg"},
			{"code": "WSH", "name": "Washington Capitals", "location": "Washington", "logo": "https://assets.nhle.com/logos/nhl/svg/WSH_light.svg"},
			{"code": "WPG", "name": "Winnipeg Jets", "location": "Winnipeg", "logo": "https://assets.nhle.com/logos/nhl/svg/WPG_light.svg"},
		}
		for _, team := range nhlTeams {
			teams = append(teams, map[string]interface{}{
				"code":     team["code"],
				"name":     team["name"],
				"location": team["location"],
				"logo":     team["logo"],
			})
		}
	case models.LeagueIdMLB:
		// MLB teams with logos
		mlbTeams := []map[string]string{
			{"code": "ARI", "name": "Arizona Diamondbacks", "location": "Arizona", "logo": "https://a.espncdn.com/i/teamlogos/mlb/500/ari.png"},
			{"code": "ATL", "name": "Atlanta Braves", "location": "Atlanta", "logo": "https://a.espncdn.com/i/teamlogos/mlb/500/atl.png"},
			{"code": "BAL", "name": "Baltimore Orioles", "location": "Baltimore", "logo": "https://a.espncdn.com/i/teamlogos/mlb/500/bal.png"},
			{"code": "BOS", "name": "Boston Red Sox", "location": "Boston", "logo": "https://a.espncdn.com/i/teamlogos/mlb/500/bos.png"},
			{"code": "CHC", "name": "Chicago Cubs", "location": "Chicago", "logo": "https://a.espncdn.com/i/teamlogos/mlb/500/chc.png"},
			{"code": "CWS", "name": "Chicago White Sox", "location": "Chicago", "logo": "https://a.espncdn.com/i/teamlogos/mlb/500/cws.png"},
			{"code": "CIN", "name": "Cincinnati Reds", "location": "Cincinnati", "logo": "https://a.espncdn.com/i/teamlogos/mlb/500/cin.png"},
			{"code": "CLE", "name": "Cleveland Guardians", "location": "Cleveland", "logo": "https://a.espncdn.com/i/teamlogos/mlb/500/cle.png"},
			{"code": "COL", "name": "Colorado Rockies", "location": "Colorado", "logo": "https://a.espncdn.com/i/teamlogos/mlb/500/col.png"},
			{"code": "DET", "name": "Detroit Tigers", "location": "Detroit", "logo": "https://a.espncdn.com/i/teamlogos/mlb/500/det.png"},
			{"code": "HOU", "name": "Houston Astros", "location": "Houston", "logo": "https://a.espncdn.com/i/teamlogos/mlb/500/hou.png"},
			{"code": "KC", "name": "Kansas City Royals", "location": "Kansas City", "logo": "https://a.espncdn.com/i/teamlogos/mlb/500/kc.png"},
			{"code": "LAA", "name": "Los Angeles Angels", "location": "Los Angeles", "logo": "https://a.espncdn.com/i/teamlogos/mlb/500/laa.png"},
			{"code": "LAD", "name": "Los Angeles Dodgers", "location": "Los Angeles", "logo": "https://a.espncdn.com/i/teamlogos/mlb/500/lad.png"},
			{"code": "MIA", "name": "Miami Marlins", "location": "Miami", "logo": "https://a.espncdn.com/i/teamlogos/mlb/500/mia.png"},
			{"code": "MIL", "name": "Milwaukee Brewers", "location": "Milwaukee", "logo": "https://a.espncdn.com/i/teamlogos/mlb/500/mil.png"},
			{"code": "MIN", "name": "Minnesota Twins", "location": "Minnesota", "logo": "https://a.espncdn.com/i/teamlogos/mlb/500/min.png"},
			{"code": "NYM", "name": "New York Mets", "location": "New York", "logo": "https://a.espncdn.com/i/teamlogos/mlb/500/nym.png"},
			{"code": "NYY", "name": "New York Yankees", "location": "New York", "logo": "https://a.espncdn.com/i/teamlogos/mlb/500/nyy.png"},
			{"code": "OAK", "name": "Oakland Athletics", "location": "Oakland", "logo": "https://a.espncdn.com/i/teamlogos/mlb/500/oak.png"},
			{"code": "PHI", "name": "Philadelphia Phillies", "location": "Philadelphia", "logo": "https://a.espncdn.com/i/teamlogos/mlb/500/phi.png"},
			{"code": "PIT", "name": "Pittsburgh Pirates", "location": "Pittsburgh", "logo": "https://a.espncdn.com/i/teamlogos/mlb/500/pit.png"},
			{"code": "SD", "name": "San Diego Padres", "location": "San Diego", "logo": "https://a.espncdn.com/i/teamlogos/mlb/500/sd.png"},
			{"code": "SF", "name": "San Francisco Giants", "location": "San Francisco", "logo": "https://a.espncdn.com/i/teamlogos/mlb/500/sf.png"},
			{"code": "SEA", "name": "Seattle Mariners", "location": "Seattle", "logo": "https://a.espncdn.com/i/teamlogos/mlb/500/sea.png"},
			{"code": "STL", "name": "St. Louis Cardinals", "location": "St. Louis", "logo": "https://a.espncdn.com/i/teamlogos/mlb/500/stl.png"},
			{"code": "TB", "name": "Tampa Bay Rays", "location": "Tampa Bay", "logo": "https://a.espncdn.com/i/teamlogos/mlb/500/tb.png"},
			{"code": "TEX", "name": "Texas Rangers", "location": "Texas", "logo": "https://a.espncdn.com/i/teamlogos/mlb/500/tex.png"},
			{"code": "TOR", "name": "Toronto Blue Jays", "location": "Toronto", "logo": "https://a.espncdn.com/i/teamlogos/mlb/500/tor.png"},
			{"code": "WSH", "name": "Washington Nationals", "location": "Washington", "logo": "https://a.espncdn.com/i/teamlogos/mlb/500/wsh.png"},
		}
		for _, team := range mlbTeams {
			teams = append(teams, map[string]interface{}{
				"code":     team["code"],
				"name":     team["name"],
				"location": team["location"],
				"logo":     team["logo"],
			})
		}
	case models.LeagueIdNFL:
		// NFL teams with logos
		nflTeams := []map[string]string{
			{"code": "ARI", "name": "Arizona Cardinals", "location": "Arizona", "logo": "https://a.espncdn.com/i/teamlogos/nfl/500/ari.png"},
			{"code": "ATL", "name": "Atlanta Falcons", "location": "Atlanta", "logo": "https://a.espncdn.com/i/teamlogos/nfl/500/atl.png"},
			{"code": "BAL", "name": "Baltimore Ravens", "location": "Baltimore", "logo": "https://a.espncdn.com/i/teamlogos/nfl/500/bal.png"},
			{"code": "BUF", "name": "Buffalo Bills", "location": "Buffalo", "logo": "https://a.espncdn.com/i/teamlogos/nfl/500/buf.png"},
			{"code": "CAR", "name": "Carolina Panthers", "location": "Carolina", "logo": "https://a.espncdn.com/i/teamlogos/nfl/500/car.png"},
			{"code": "CHI", "name": "Chicago Bears", "location": "Chicago", "logo": "https://a.espncdn.com/i/teamlogos/nfl/500/chi.png"},
			{"code": "CIN", "name": "Cincinnati Bengals", "location": "Cincinnati", "logo": "https://a.espncdn.com/i/teamlogos/nfl/500/cin.png"},
			{"code": "CLE", "name": "Cleveland Browns", "location": "Cleveland", "logo": "https://a.espncdn.com/i/teamlogos/nfl/500/cle.png"},
			{"code": "DAL", "name": "Dallas Cowboys", "location": "Dallas", "logo": "https://a.espncdn.com/i/teamlogos/nfl/500/dal.png"},
			{"code": "DEN", "name": "Denver Broncos", "location": "Denver", "logo": "https://a.espncdn.com/i/teamlogos/nfl/500/den.png"},
			{"code": "DET", "name": "Detroit Lions", "location": "Detroit", "logo": "https://a.espncdn.com/i/teamlogos/nfl/500/det.png"},
			{"code": "GB", "name": "Green Bay Packers", "location": "Green Bay", "logo": "https://a.espncdn.com/i/teamlogos/nfl/500/gb.png"},
			{"code": "HOU", "name": "Houston Texans", "location": "Houston", "logo": "https://a.espncdn.com/i/teamlogos/nfl/500/hou.png"},
			{"code": "IND", "name": "Indianapolis Colts", "location": "Indianapolis", "logo": "https://a.espncdn.com/i/teamlogos/nfl/500/ind.png"},
			{"code": "JAX", "name": "Jacksonville Jaguars", "location": "Jacksonville", "logo": "https://a.espncdn.com/i/teamlogos/nfl/500/jax.png"},
			{"code": "KC", "name": "Kansas City Chiefs", "location": "Kansas City", "logo": "https://a.espncdn.com/i/teamlogos/nfl/500/kc.png"},
			{"code": "LV", "name": "Las Vegas Raiders", "location": "Las Vegas", "logo": "https://a.espncdn.com/i/teamlogos/nfl/500/lv.png"},
			{"code": "LAC", "name": "Los Angeles Chargers", "location": "Los Angeles", "logo": "https://a.espncdn.com/i/teamlogos/nfl/500/lac.png"},
			{"code": "LAR", "name": "Los Angeles Rams", "location": "Los Angeles", "logo": "https://a.espncdn.com/i/teamlogos/nfl/500/lar.png"},
			{"code": "MIA", "name": "Miami Dolphins", "location": "Miami", "logo": "https://a.espncdn.com/i/teamlogos/nfl/500/mia.png"},
			{"code": "MIN", "name": "Minnesota Vikings", "location": "Minnesota", "logo": "https://a.espncdn.com/i/teamlogos/nfl/500/min.png"},
			{"code": "NE", "name": "New England Patriots", "location": "New England", "logo": "https://a.espncdn.com/i/teamlogos/nfl/500/ne.png"},
			{"code": "NO", "name": "New Orleans Saints", "location": "New Orleans", "logo": "https://a.espncdn.com/i/teamlogos/nfl/500/no.png"},
			{"code": "NYG", "name": "New York Giants", "location": "New York", "logo": "https://a.espncdn.com/i/teamlogos/nfl/500/nyg.png"},
			{"code": "NYJ", "name": "New York Jets", "location": "New York", "logo": "https://a.espncdn.com/i/teamlogos/nfl/500/nyj.png"},
			{"code": "PHI", "name": "Philadelphia Eagles", "location": "Philadelphia", "logo": "https://a.espncdn.com/i/teamlogos/nfl/500/phi.png"},
			{"code": "PIT", "name": "Pittsburgh Steelers", "location": "Pittsburgh", "logo": "https://a.espncdn.com/i/teamlogos/nfl/500/pit.png"},
			{"code": "SF", "name": "San Francisco 49ers", "location": "San Francisco", "logo": "https://a.espncdn.com/i/teamlogos/nfl/500/sf.png"},
			{"code": "SEA", "name": "Seattle Seahawks", "location": "Seattle", "logo": "https://a.espncdn.com/i/teamlogos/nfl/500/sea.png"},
			{"code": "TB", "name": "Tampa Bay Buccaneers", "location": "Tampa Bay", "logo": "https://a.espncdn.com/i/teamlogos/nfl/500/tb.png"},
			{"code": "TEN", "name": "Tennessee Titans", "location": "Tennessee", "logo": "https://a.espncdn.com/i/teamlogos/nfl/500/ten.png"},
			{"code": "WSH", "name": "Washington Commanders", "location": "Washington", "logo": "https://a.espncdn.com/i/teamlogos/nfl/500/wsh.png"},
		}
		for _, team := range nflTeams {
			teams = append(teams, map[string]interface{}{
				"code":     team["code"],
				"name":     team["name"],
				"location": team["location"],
				"logo":     team["logo"],
			})
		}
	case models.LeagueIdCFL:
		// CFL teams - logos will be handled by frontend fallback
		cflTeams := []map[string]string{
			{"code": "BC", "name": "BC Lions", "location": "Vancouver"},
			{"code": "CGY", "name": "Calgary Stampeders", "location": "Calgary"},
			{"code": "EDM", "name": "Edmonton Elks", "location": "Edmonton"},
			{"code": "HAM", "name": "Hamilton Tiger-Cats", "location": "Hamilton"},
			{"code": "MTL", "name": "Montreal Alouettes", "location": "Montreal"},
			{"code": "OTT", "name": "Ottawa Redblacks", "location": "Ottawa"},
			{"code": "SSK", "name": "Saskatchewan Roughriders", "location": "Saskatchewan"},
			{"code": "TOR", "name": "Toronto Argonauts", "location": "Toronto"},
			{"code": "WPG", "name": "Winnipeg Blue Bombers", "location": "Winnipeg"},
		}

		// Get monitored teams for CFL
		monitoredTeams := config.GetStringSlice("watch.cfl")

		for _, team := range cflTeams {
			// Check if this team is being monitored
			isMonitored := false
			for _, monitoredTeam := range monitoredTeams {
				if monitoredTeam == "*" || strings.EqualFold(monitoredTeam, team["code"]) {
					isMonitored = true
					break
				}
			}

			// Only add teams that are being monitored
			if isMonitored {
				teams = append(teams, map[string]interface{}{
					"code":     team["code"],
					"name":     team["name"],
					"location": team["location"],
					"logo":     "", // Empty logo - frontend will show team code as fallback
				})
			}
		}
	case models.LeagueIdIIHF:
		// IIHF: the real teams of the configured tournaments (knockout
		// placeholders such as "QF" are never offered).
		for _, team := range iihfServices.Default().Teams() {
			teams = append(teams, map[string]interface{}{
				"code":     team.Code,
				"name":     team.Name,
				"location": "",
				"logo":     "",
			})
		}
	case models.LeagueIdOlympicMensHockey, models.LeagueIdOlympicWomensHockey:
		// Olympic ice hockey: country codes (same list for men's and women's)
		olympicTeams := []map[string]string{
			{"code": "CAN", "name": "Canada", "location": ""},
			{"code": "USA", "name": "United States", "location": ""},
			{"code": "FIN", "name": "Finland", "location": ""},
			{"code": "SWE", "name": "Sweden", "location": ""},
			{"code": "SUI", "name": "Switzerland", "location": ""},
			{"code": "CZE", "name": "Czech Republic", "location": ""},
			{"code": "SVK", "name": "Slovakia", "location": ""},
			{"code": "GER", "name": "Germany", "location": ""},
			{"code": "LAT", "name": "Latvia", "location": ""},
			{"code": "NOR", "name": "Norway", "location": ""},
			{"code": "DEN", "name": "Denmark", "location": ""},
			{"code": "ITA", "name": "Italy", "location": ""},
			{"code": "CHN", "name": "China", "location": ""},
			{"code": "JPN", "name": "Japan", "location": ""},
			{"code": "AUT", "name": "Austria", "location": ""},
			{"code": "KAZ", "name": "Kazakhstan", "location": ""},
			{"code": "FRA", "name": "France", "location": ""},
			{"code": "GBR", "name": "Great Britain", "location": ""},
		}
		for _, team := range olympicTeams {
			teams = append(teams, map[string]interface{}{
				"code":     team["code"],
				"name":     team["name"],
				"location": team["location"],
				"logo":     "",
			})
		}
	}

	c.JSON(http.StatusOK, ApiResponse{
		Success: true,
		Data:    teams,
	})
}

// --- Home Assistant integration handlers ---

// getHomeAssistantStatus godoc
// @Summary      Get Home Assistant connection status
// @Description  Checks the connection status to Home Assistant and returns configuration details
// @Tags         homeassistant
// @Accept       json
// @Produce      json
// @Success      200  {object}  ApiResponse{data=object}
// @Failure      500  {object}  ApiResponse
// @Router       /homeassistant/status [get]
func getHomeAssistantStatus(c *gin.Context) {
	connected, source, message := homeassistant.CheckConnection(3 * time.Second)
	url, token, _ := homeassistant.ResolveHA()
	c.JSON(http.StatusOK, ApiResponse{
		Success: true,
		Data: map[string]interface{}{
			"connected": connected,
			"source":    source,
			"message":   message,
			"url":       url,
			"tokenSet":  token != "",
		},
	})
}

// getHomeAssistantConfig godoc
// @Summary      Get Home Assistant configuration
// @Description  Returns the current Home Assistant configuration (URL and token status)
// @Tags         homeassistant
// @Accept       json
// @Produce      json
// @Success      200  {object}  ApiResponse{data=object}
// @Failure      500  {object}  ApiResponse
// @Router       /homeassistant/config [get]
func getHomeAssistantConfig(c *gin.Context) {
	// Show what is configured in viper (not necessarily active if env overrides)
	configuredURL := config.GetString("home_assistant.url")
	configuredToken := config.GetString("home_assistant.access_token")
	c.JSON(http.StatusOK, ApiResponse{
		Success: true,
		Data: map[string]interface{}{
			"configured": map[string]interface{}{
				"url":      configuredURL,
				"tokenSet": configuredToken != "",
			},
		},
	})
}

type haConfigBody struct {
	URL         string `json:"url" example:"http://homeassistant.local:8123"`
	AccessToken string `json:"accessToken" example:"your-long-lived-access-token"`
	ClearToken  bool   `json:"clearToken" example:"false"`
}

// setHomeAssistantConfig godoc
// @Summary      Update Home Assistant configuration
// @Description  Updates the Home Assistant URL and access token for integration
// @Tags         homeassistant
// @Accept       json
// @Produce      json
// @Param        body  body      haConfigBody  true  "Home Assistant configuration"
// @Success      200   {object}  ApiResponse
// @Failure      400   {object}  ApiResponse
// @Failure      500   {object}  ApiResponse
// @Router       /homeassistant/config [post]
func setHomeAssistantConfig(c *gin.Context) {
	var body haConfigBody
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, ApiResponse{Success: false, Message: "Invalid JSON"})
		return
	}

	// Validate the URL before touching any config state at all. This endpoint
	// is unauthenticated, so this is the primary defense against it being used
	// to point Goalfeed's Home Assistant access token at an attacker-controlled
	// host; see utils.ValidateHomeAssistantURL for the exact rules.
	trimmedURL := strings.TrimSpace(body.URL)
	if trimmedURL != "" {
		allowRemote := config.GetBool("home_assistant.allow_remote_url")
		if err := utils.ValidateHomeAssistantURL(trimmedURL, allowRemote); err != nil {
			c.JSON(http.StatusBadRequest, ApiResponse{
				Success: false,
				Message: fmt.Sprintf("Rejected Home Assistant url: %v. If this is a genuinely remote Home Assistant instance, set home_assistant.allow_remote_url: true in config.yaml.", err),
			})
			return
		}
	}

	// Update viper values (together, so no reader sees a half-applied change)
	updates := map[string]interface{}{}
	if trimmedURL != "" {
		updates["home_assistant.url"] = trimmedURL
	}
	if body.ClearToken {
		updates["home_assistant.access_token"] = ""
	} else if strings.TrimSpace(body.AccessToken) != "" {
		updates["home_assistant.access_token"] = body.AccessToken
	}
	config.SetAll(updates)

	// Persisting to disk is opt-in: without it, a change made through this
	// unauthenticated API applies only to the running process, and a restart
	// reverts to whatever is on disk in config.yaml / the environment.
	message := "Configuration updated"
	if config.GetBool("web.allow_config_writes") {
		if err := config.WriteConfig(); err != nil {
			log.Printf("Failed to write config: %v", err)
		}
	} else {
		message = "Configuration updated for this session only (not persisted to disk). Set web.allow_config_writes: true in config.yaml to allow this API to write config.yaml."
	}

	// Log a line for visibility and trigger baseline/refresh
	utils.GetLogger().Info("Home Assistant configuration updated via API")
	go homeassistant.PublishBaselineForMonitoredTeams()
	go refreshActiveGamesInternal()
	c.JSON(http.StatusOK, ApiResponse{Success: true, Message: message})
}

func buildFrontend() error {
	frontendDir := "./web/frontend"

	// A release archive ships the already-built frontend and no source tree.
	// If the built assets are present there is nothing to build, and demanding
	// package.json here would send release users off to install Node for a
	// problem they don't have.
	if _, err := os.Stat(filepath.Join(frontendDir, "build", "index.html")); err == nil {
		return nil
	}

	// Check if package.json exists
	if _, err := os.Stat(filepath.Join(frontendDir, "package.json")); os.IsNotExist(err) {
		return fmt.Errorf("no prebuilt frontend at %s/build and no package.json in %s to build one from", frontendDir, frontendDir)
	}

	// Check if npm is available
	if _, err := exec.LookPath("npm"); err != nil {
		return fmt.Errorf("npm not found. Please install Node.js and npm")
	}

	// Check if build directory already exists
	buildDir := filepath.Join(frontendDir, "build")
	if _, err := os.Stat(buildDir); os.IsNotExist(err) {
		// Run npm install
		installCmd := exec.Command("npm", "install")
		installCmd.Dir = frontendDir
		if err := installCmd.Run(); err != nil {
			return fmt.Errorf("npm install failed: %v", err)
		}

		// Run npm run build
		buildCmd := exec.Command("npm", "run", "build")
		buildCmd.Dir = frontendDir
		if err := buildCmd.Run(); err != nil {
			return fmt.Errorf("npm run build failed: %v", err)
		}
	}

	return nil
}

func StartWebServer(port string) {
	// Use the refactored version for better testability
	StartWebServerRefactored(port)
}
