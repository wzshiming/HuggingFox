package spaces

import (
	"context"
	"errors"
	"io"
	"time"
)

// job is one start of a Space, handed to a runner once its files are fetched and its card is parsed.
type job struct {
	id, sub, sha string
	committed    time.Time // when sha was committed; zero when unknown
	dir          string    // the Space's files at sha; the runner may move it
	files        []string
	card         Card
	mounts       []Mount
	log          io.Writer // build output, shown on the Space page
	lowMemory    bool      // the models fit only in the precision they are stored in
	warnings     []string  // what the runner found missing; shown on the Space page
}

// instance is a started Space: ref names it to the runner, addr is where its app listens,
// mounts are the linked repositories it got mounted.
type instance struct {
	ref, addr string
	mounts    []Mount
}

// adopted is a Space instance found running when the hub started.
type adopted struct {
	id, sha string
	instance
}

// runner starts and stops Space apps; hostRunner runs them as processes, tests fake it.
type runner interface {
	// start builds or prepares the Space and starts its app. Errors carrying a stage (stageError) set it.
	start(ctx context.Context, j *job) (instance, error)
	// alive reports whether the instance still runs; when it stopped, the error explains why.
	alive(ctx context.Context, ref string) error
	logs(ctx context.Context, ref string, tail int) (string, error)
	// stop stops every instance of a Space.
	stop(ctx context.Context, id string) error
	adopt(ctx context.Context) ([]adopted, error)
	// mounts reports whether linked repositories can be mounted into the Space.
	mounts() bool
	// hardware names what the Space runs on, as the runtime's current hardware.
	hardware() string
}

// stageError is a start failure that belongs to a given stage.
type stageError struct {
	stage string
	err   error
}

func (e *stageError) Error() string { return e.err.Error() }
func (e *stageError) Unwrap() error { return e.err }

func atStage(stage string, err error) error {
	if err == nil {
		return nil
	}
	return &stageError{stage: stage, err: err}
}

// stageOf returns the stage a start error belongs to, BUILD_ERROR by default.
func stageOf(err error) string {
	var se *stageError
	if errors.As(err, &se) {
		return se.stage
	}
	return StageBuildError
}

// errStopped is what alive reports for an instance that stopped without more to say.
var errStopped = errors.New("the app stopped")
