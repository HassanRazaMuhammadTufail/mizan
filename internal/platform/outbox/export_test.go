package outbox

// Test-only access to fault injection.

// ErrCrashed is what Run returns when a crash hook fired.
var ErrCrashed = errCrashed

// Crash stages for SetCrash.
const (
	StageAfterMark    = stageAfterMark
	StageAfterProduce = stageAfterProduce
)

// SetCrash makes p stop dead at a stage when f returns true. Call before Run.
func SetCrash(p *Publisher, f func(stage string, batch int) bool) { p.hooks.crash = f }

// SetMarkBeforeAck turns p into the broken variant that marks rows before
// sending them. Call before Run.
func SetMarkBeforeAck(p *Publisher) { p.hooks.markBeforeAck = true }

// BackendPID is the database backend of p's lease session (valid while it
// leads).
func BackendPID(p *Publisher) uint32 { return p.pid.Load() }
