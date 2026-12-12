// Command s3g queries the meetgor.com blog as a SQLite database, through
// the s3g API or, after `s3g pull`, from a local copy with no network.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/Mr-Destructive/sqlite-static-site-generator/pkg/api"
	"github.com/Mr-Destructive/sqlite-static-site-generator/pkg/blogdb"
	"github.com/Mr-Destructive/sqlite-static-site-generator/pkg/client"
)

// Exit codes.
const (
	exitOK          = 0
	exitError       = 1 // anything else
	exitUsage       = 2 // bad flags or arguments
	exitNotFound    = 3 // no such post (or an ambiguous slug)
	exitInvalid     = 4 // the API rejected the query or request
	exitUnavailable = 5 // network or server error, or no local database
)

var version = "dev"

// app is one invocation of the CLI.
type app struct {
	stdin          io.Reader
	stdout, stderr io.Writer
	getenv         env
	stdinTTY       bool
	stdoutTTY      bool
	width          int

	cfg     config
	flagURL string
	flagDB  string
	offline bool

	db *blogdb.DB
	c  *client.Client
}

// usageError marks errors in how the command was called.
type usageError struct{ error }

func usagef(format string, args ...any) error { return usageError{fmt.Errorf(format, args...)} }

var errNoLocalDB = errors.New("no local database")

func (a *app) printer() *printer {
	noColor := a.getenv("NO_COLOR") != "" || a.getenv("TERM") == "dumb"
	return &printer{w: a.stdout, tty: a.stdoutTTY, color: a.stdoutTTY && !noColor, width: a.width}
}

// client returns the API client: remote, or in-process over the local
// database when offline.
func (a *app) client() (*client.Client, error) {
	if a.c != nil {
		return a.c, nil
	}
	if a.flagURL != "" {
		a.cfg.URL = a.flagURL
	}
	if a.flagDB != "" {
		a.cfg.DB, a.offline = a.flagDB, true
	}
	if a.offline || a.cfg.Offline {
		if _, err := os.Stat(a.cfg.DB); err != nil {
			return nil, fmt.Errorf("%w at %s; run `s3g pull` first", errNoLocalDB, a.cfg.DB)
		}
		db, err := blogdb.Open(a.cfg.DB)
		if err != nil {
			return nil, err
		}
		srv, err := api.New(db, api.Options{})
		if err != nil {
			return nil, err
		}
		a.db, a.c = db, client.NewLocal(srv)
		return a.c, nil
	}
	a.c = client.New(a.cfg.URL)
	a.c.UserAgent = "s3g/" + version
	return a.c, nil
}

func (a *app) close() {
	if a.db != nil {
		a.db.Close()
	}
}

// exitCode maps an error to an exit code and prints it.
func (a *app) exitCode(err error) int {
	if err == nil {
		return exitOK
	}
	msg := err.Error()
	code := exitError
	var ue usageError
	var ne net.Error
	var oe *net.OpError
	switch status := client.StatusOf(err); {
	case errors.As(err, &ue):
		code = exitUsage
	case errors.As(err, new(*notFoundError)):
		code = exitNotFound
	case status == http.StatusNotFound || status == http.StatusMultipleChoices:
		code = exitNotFound
	case status >= 400 && status < 500:
		code = exitInvalid
	case status >= 500, errors.Is(err, errNoLocalDB), errors.As(err, &ne), errors.As(err, &oe):
		code = exitUnavailable
	}
	var ce *client.Error
	if errors.As(err, &ce) && ce.Problem != nil {
		msg = ce.Problem.Title
		if ce.Problem.Detail != "" {
			msg += ": " + ce.Problem.Detail
		}
		for _, fe := range ce.Problem.Errors {
			msg += fmt.Sprintf("\n  %s: %s", fe.Name, fe.Reason)
		}
	}
	fmt.Fprintf(a.stderr, "s3g: %s\n", termSafe(msg))
	return code
}

func newApp(stdin io.Reader, stdout, stderr io.Writer, getenv env) *app {
	a := &app{stdin: stdin, stdout: stdout, stderr: stderr, getenv: getenv}
	if f, ok := stdin.(*os.File); ok {
		a.stdinTTY = term.IsTerminal(int(f.Fd()))
	}
	if f, ok := stdout.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		a.stdoutTTY = true
		a.width, _, _ = term.GetSize(int(f.Fd()))
	}
	return a
}

func (a *app) root() *cobra.Command {
	root := &cobra.Command{
		Use:   "s3g",
		Short: "Query the meetgor.com blog as a SQLite database",
		Long: `s3g queries the meetgor.com blog as a SQLite database.

With no arguments on a terminal, s3g starts an interactive SQL shell.
With SQL on stdin, it runs it like "s3g query".

By default s3g calls the s3g API. After "s3g pull", --offline (or
S3G_OFFLINE=1) runs everything against the local copy, with no network.`,
		Example: `  s3g query "SELECT section, COUNT(*) FROM posts GROUP BY section"
  s3g posts ls --section til --since 2025-01-01
  s3g search "http query method"
  s3g pull && s3g --offline stats`,
		Version:       version,
		SilenceUsage:  true,
		SilenceErrors: true,
		Args:          cobra.NoArgs,
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := loadConfig(a.getenv)
			if err != nil {
				return usageError{err}
			}
			a.cfg = cfg
			return nil
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			if !a.stdinTTY {
				return a.runQuery(cmd.Context(), queryOpts{fromStdin: true})
			}
			return a.shell(cmd.Context())
		},
	}
	root.SetIn(a.stdin)
	root.SetOut(a.stdout)
	root.SetErr(a.stderr)
	root.SetFlagErrorFunc(func(_ *cobra.Command, err error) error { return usageError{err} })
	pf := root.PersistentFlags()
	pf.StringVar(&a.flagURL, "url", "", "API base URL (env S3G_URL)")
	pf.BoolVar(&a.offline, "offline", false, "use the local database from `s3g pull` (env S3G_OFFLINE)")
	pf.StringVar(&a.flagDB, "db", "", "use this local database file; implies --offline (env S3G_DB)")
	root.SetHelpTemplate(root.HelpTemplate() + `
Configuration:
  Flags override environment variables, which override the config file
  ($XDG_CONFIG_HOME/s3g/config, or S3G_CONFIG), lines of "key = value":
    url = https://sqlite-static-site-generator.vercel.app
    offline = false
    db = ~/.local/share/s3g/s3g.db
  NO_COLOR turns off colors.

Exit codes:
  0 ok, 1 error, 2 usage, 3 not found, 4 query or request rejected,
  5 network or server error, or no local database.
`)
	root.AddCommand(a.queryCmd(), a.postsCmd(), a.searchCmd(), a.schemaCmd(), a.statsCmd(),
		a.renderCmd(), a.pullCmd(), a.shellCmd(), a.serveCmd(), a.dbCmd())
	return root
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer, getenv env) int {
	a := newApp(stdin, stdout, stderr, getenv)
	defer a.close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	root := a.root()
	root.SetArgs(args)
	err := root.ExecuteContext(ctx)
	// Cobra's own argument and flag-group errors are usage errors.
	if err != nil {
		for _, p := range []string{"unknown command", "if any flags in the group", "accepts ", "requires at least"} {
			if strings.HasPrefix(err.Error(), p) {
				err = usageError{err}
			}
		}
	}
	return a.exitCode(err)
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr, os.Getenv))
}
