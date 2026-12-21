package inbox

// Test-only access to fault injection.

// ErrCrashed is what Run returns when the crash hook fired.
var ErrCrashed = errCrashed

// StageAfterDBCommit is the crash stage: a record's transaction has
// committed, its offset has not.
const StageAfterDBCommit = stageAfterDBCommit

// SetCrash makes c stop dead when f returns true after a record's database
// commit; finished counts the records c has finished. Call before Run.
func SetCrash(c *Consumer, f func(stage string, finished int) bool) { c.hooks.crash = f }
