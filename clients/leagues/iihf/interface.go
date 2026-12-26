package iihf

// IIIHFApiClient is the IIHF game-center adapter used by the IIHF service.
// Every call returns an error rather than a zero struct when the answer is
// missing, unreadable or not the expected document, so the caller can keep
// its last good state instead of reading a fake 0-0.
type IIIHFApiClient interface {
	GetSchedule(tournamentID int) (Schedule, error)
	GetGame(tournamentID, gameNumber int) (Game, error)
	GetTournament(tournamentID int) (Tournament, error)
}
