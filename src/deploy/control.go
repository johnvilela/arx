package deploy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"
)

// controlLimit is the time that a start, a stop or a restart has. The tests
// make it short. The text and the README name it too: change them together.
var controlLimit = time.Minute

// Control starts, stops or restarts the containers of a service and keeps
// their data. The output of Docker goes to out. Without containers, start
// fails, but stop and restart do nothing and give no error.
func Control(ctx context.Context, socket string, id int64, action string, out io.Writer) error {
	if action != "start" && action != "stop" && action != "restart" {
		return errors.New("invalid action")
	}
	// The daemon ends what it began, also after the end of the command.
	slow := fmt.Errorf("The %s took more than 1 minute: arx waits no longer, but Docker can still end it.", action)
	ctx, cancel := context.WithTimeoutCause(ctx, controlLimit, slow)
	defer cancel()
	err := compose(ctx, socket, id, project{}, out, action)
	// Docker only says "signal: killed", as when the server has no memory.
	if err != nil && context.Cause(ctx) == slow {
		return slow
	}
	return err
}

// Logs writes the last 200 lines of each container of a service to out, then
// the new lines until the context ends. Docker also ends it when the last
// container stops.
func Logs(ctx context.Context, socket string, id int64, out io.Writer) error {
	return compose(ctx, socket, id, project{}, out, "logs", "--follow", "--tail", "200", "--timestamps")
}
