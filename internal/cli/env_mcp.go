package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/Thadopz/telltale/internal/appconfig"
	"github.com/Thadopz/telltale/internal/envbridge"
	"github.com/Thadopz/telltale/internal/runtime"
	"github.com/Thadopz/telltale/internal/storage"
	"github.com/gogf/gf/v2/frame/g"
)

func runEnvMCP(ctx context.Context, args []string, configDir string) (err error) {
	flags := flag.NewFlagSet("telltale env-mcp", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	conversationID := flags.String("conversation-id", "", "conversation label for the environment run")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return usageError(err)
	}
	if flags.NArg() != 0 {
		return usageError(fmt.Errorf("unexpected argument %q", flags.Arg(0)))
	}
	ctx = quietCommandContext(ctx)
	logger := g.Log()
	previousWriter, previousStdout := logger.GetWriter(), logger.GetConfig().StdoutPrint
	logger.SetWriter(os.Stderr)
	logger.SetStdoutPrint(false)
	defer func() {
		logger.SetWriter(previousWriter)
		logger.SetStdoutPrint(previousStdout)
	}()
	configure(ctx, configDir)
	if err := appconfig.ValidateRuntimeSecurity(ctx); err != nil {
		return runtimeError(err)
	}
	if err := storage.Initialize(ctx); err != nil {
		return runtimeError(err)
	}
	session, err := runtime.NewEnvironment(ctx, *conversationID)
	if err != nil {
		return runtimeError(err)
	}
	defer func() {
		if closeErr := session.Close(); closeErr != nil {
			err = errors.Join(err, runtimeError(closeErr))
		}
	}()
	if err := envbridge.New(session, envbridge.Options{}).ServeStdio(ctx, os.Stdin, os.Stdout); err != nil && !errors.Is(err, io.EOF) {
		return runtimeError(err)
	}
	return nil
}
