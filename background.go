package main

import "sync"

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
