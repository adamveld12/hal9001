package sandbox

import "context"

type standInsKey struct{}

// WithStandIns marks a command that reaches the session's repos through their stand-ins. Only a command whose pushes
// the caller forwards afterwards (GitSet.Sync) should be marked: any other would push to a stand-in and nowhere else.
func WithStandIns(ctx context.Context) context.Context {
	return context.WithValue(ctx, standInsKey{}, true)
}

func standIns(ctx context.Context) bool {
	marked, _ := ctx.Value(standInsKey{}).(bool)
	return marked
}
