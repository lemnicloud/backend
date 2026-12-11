package abcli

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// Options configure a hosted (MCP) run.
type Options struct {
	// Level is the MCP tool's access level. A command of another level is refused.
	Level string
	// Format is the output format. Empty means toon.
	Format string
	// MaxWait caps how long a command follows work, below a tool host's call limit.
	MaxWait time.Duration
}

// rootEnv is what a command tree needs from its host.
type rootEnv struct {
	version string
	origin  string
	// client returns the API client for the namespace selection, which may be empty.
	client func(ctx context.Context, namespace string) (*Client, error)
	// savedNamespace is the namespace abcli namespace use saved, if any.
	savedNamespace func() string
	envNamespace   string
	format         string
	interactive    bool
	hosted         bool
	maxWait        time.Duration
	in             io.Reader
	width          int
}

const levelAnnotation = "abcli-level"

// NewTerminalCommand builds the terminal CLI.
func NewTerminalCommand(version, origin, key, namespace string) (*cobra.Command, error) {
	format := os.Getenv(FormatEnv)
	if format == "" {
		format = FormatHuman
	}
	env := rootEnv{
		version: version,
		origin:  origin,
		client: func(ctx context.Context, selection string) (*Client, error) {
			credential, err := terminalCredential(ctx, origin, key)
			if err != nil {
				return nil, err
			}
			if credential == "" {
				return nil, usage("sign in with abcli login, or set ANGELBASE_API_KEY")
			}
			client, err := NewClient(origin, credential, "", nil)
			if err != nil {
				return nil, usage("%s", err)
			}
			return client.WithNamespace(selection), nil
		},
		savedNamespace: func() string { return readSavedNamespace(origin) },
		envNamespace:   namespace,
		format:         format,
		interactive:    isTerminal(),
		in:             os.Stdin,
		width:          terminalWidth(),
	}
	root := newRoot(env)
	root.AddCommand(updateCommand(origin), loginCommand(origin), logoutCommand(origin))
	return root, nil
}

// Run runs one command for MCP and returns its output.
func Run(ctx context.Context, args []string, client *Client, options Options) (string, error) {
	format := options.Format
	if format == "" {
		format = FormatTOON
	}
	env := rootEnv{
		client: func(_ context.Context, selection string) (*Client, error) {
			return client.WithNamespace(selection), nil
		},
		savedNamespace: func() string { return "" },
		format:         format,
		hosted:         true,
		maxWait:        options.MaxWait,
		in:             strings.NewReader(""),
		width:          120,
	}
	// The gate parses on its own command tree, so the run below starts from
	// unparsed flags.
	if leaf, rest, err := newRoot(env).Find(args); err == nil && leaf != nil && !hostedHelp(args) {
		if level := leafLevel(leaf, rest); level != "" && options.Level != "" && level != options.Level {
			return "", usage("abcli %s is a %s command. Run it with %s", leaf.CommandPath()[len("abcli "):], levelName(level), ToolForLevel(level))
		}
	}
	root := newRoot(env)
	var out, errOut bytes.Buffer
	root.SetArgs(args)
	root.SetOut(&out)
	root.SetErr(&errOut)
	root.SetIn(strings.NewReader(""))
	err := root.ExecuteContext(ctx)
	if err != nil {
		return "", err
	}
	return out.String(), nil
}

func levelName(level string) string {
	switch level {
	case LevelRead:
		return "Read"
	case LevelDelete:
		return "Delete"
	}
	return "Write"
}

// leafLevel is the access level of leaf, run with rest (the args after the command path).
// The api command's level depends on its method, its first positional argument once every
// flag, global ones such as --namespace included, is parsed out. Args that don't parse
// can't run, so they count as the strictest level rather than slipping past the gate.
func leafLevel(leaf *cobra.Command, rest []string) string {
	level := leaf.Annotations[levelAnnotation]
	if leaf.Name() != "api" {
		return level
	}
	if err := leaf.ParseFlags(rest); err != nil {
		return LevelDelete
	}
	if positional := leaf.Flags().Args(); len(positional) > 0 {
		return apiLevel(positional[0])
	}
	return level
}

var groups = []*cobra.Group{
	{ID: "services", Title: "Services"},
	{ID: "network", Title: "Domains, routes, and networks"},
	{ID: "storage", Title: "Storage"},
	{ID: "namespace", Title: "Namespace"},
	{ID: "platform", Title: "Platform"},
	{ID: "cli", Title: "Account and CLI"},
}

func newRoot(env rootEnv) *cobra.Command {
	root := &cobra.Command{
		Use:   "abcli",
		Short: "Deploy and manage angelbase services",
		Long: "Deploy and manage angelbase services from the terminal.\n\n" +
			"Commands are abcli <noun> <verb>, and every resource is named the way you named it.\n" +
			"Sign in with abcli login, or set ANGELBASE_API_KEY.",
		Example:       "  abcli service list\n  abcli service deploy web\n  abcli env set web LOG_LEVEL=debug\n  abcli service logs web -f",
		Version:       env.version,
		SilenceUsage:  true,
		SilenceErrors: true,
		Args:          cobra.NoArgs,
		RunE:          func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	root.SetVersionTemplate("{{.Version}}\n")
	root.AddGroup(groups...)
	root.SetHelpCommandGroupID("cli")
	root.SetCompletionCommandGroupID("cli")
	root.CompletionOptions.HiddenDefaultCmd = env.hosted
	format := env.format
	namespaceFlag := ""
	root.PersistentFlags().StringVarP(&namespaceFlag, "namespace", "n", "", "Namespace slug to act in. "+NamespaceEnv+" or abcli namespace use sets the default.")
	root.PersistentFlags().StringVar(&format, "format", format, "Output format: human, json, yaml, or toon. "+FormatEnv+" sets the default.")
	root.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		return usage("%s\n\nUsage: %s", err, cmd.UseLine())
	})

	nounCommands := map[string]*cobra.Command{}
	for _, n := range sortedNouns() {
		group := &cobra.Command{
			Use:     n.Name,
			Short:   n.Short,
			GroupID: n.Group,
			Args:    cobra.NoArgs,
			RunE:    func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
		}
		if alias := pluralNoun(n.Name); alias != "" {
			group.Aliases = []string{alias}
		}
		root.AddCommand(group)
		nounCommands[n.Name] = group
	}
	for _, spec := range commands {
		spec := spec
		leaf := &cobra.Command{
			Use:                spec.Usage()[len(spec.Noun)+1:],
			Short:              spec.Short,
			Long:               commandLong(spec),
			Example:            commandExamples(spec),
			Annotations:        map[string]string{levelAnnotation: spec.Level},
			DisableFlagParsing: spec.Dynamic,
			Args:               argsValidator(spec),
			RunE: func(cmd *cobra.Command, args []string) error {
				if err := checkFormat(format); err != nil {
					return err
				}
				selection := namespaceFlag
				if selection == "" {
					selection = env.envNamespace
				}
				if selection == "" {
					selection = env.savedNamespace()
				}
				x := &ctx{
					Context: cmd.Context(), cmd: spec, args: args, flags: cmd.Flags(),
					out: cmd.OutOrStdout(), errOut: cmd.ErrOrStderr(), in: env.in,
					format: format, interactive: env.interactive && format == FormatHuman,
					maxWait: env.maxWait, hosted: env.hosted, width: env.width,
				}
				if spec.Dynamic {
					x.flags = pflag.NewFlagSet(spec.Name(), pflag.ContinueOnError)
				}
				client, err := env.client(cmd.Context(), selection)
				if err != nil {
					return err
				}
				x.client = client
				x.rootFormat = &format
				x.rootNamespace = &namespaceFlag
				x.env = &env
				return spec.Run(x)
			},
		}
		for _, f := range spec.Flags {
			addFlag(leaf.Flags(), f)
		}
		if spec.Noun == "" {
			root.AddCommand(leaf)
			continue
		}
		nounCommands[spec.Noun].AddCommand(leaf)
	}
	for _, c := range root.Commands() {
		if c.GroupID == "" && c.Name() != "help" && c.Name() != "completion" {
			c.GroupID = "cli"
		}
	}
	return root
}

func addFlag(fs *pflag.FlagSet, f flag) {
	switch f.Kind {
	case kindBool:
		fs.BoolP(f.Name, f.Short, f.Default == "true", f.Help)
	case kindInt:
		n := 0
		fmt.Sscan(f.Default, &n)
		fs.IntP(f.Name, f.Short, n, f.Help)
	case kindStrings:
		fs.StringArrayP(f.Name, f.Short, nil, f.Help)
	default:
		fs.StringP(f.Name, f.Short, f.Default, f.Help)
	}
}

// pluralNoun is the plural alias of a noun, so abcli services list also works.
func pluralNoun(name string) string {
	switch name {
	case "env", "platform", "api":
		return ""
	case "namespace", "service", "release", "deployment", "action", "domain", "route", "volume", "snapshot", "network", "backup", "secret", "job", "webhook", "member", "runtime", "tier":
		return name + "s"
	}
	return ""
}

func argsValidator(spec *command) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		if spec.Dynamic {
			return nil
		}
		required, maximum := 0, 0
		for _, a := range spec.Args {
			if !a.Optional {
				required++
			}
			maximum++
			if a.Variadic {
				maximum = -1
				break
			}
		}
		if len(args) < required || (maximum >= 0 && len(args) > maximum) {
			return usage("expected %s\n\nUsage: abcli %s", argCount(spec), spec.Usage())
		}
		return nil
	}
}

func argCount(spec *command) string {
	var names []string
	for _, a := range spec.Args {
		if !a.Optional {
			names = append(names, "<"+a.Name+">")
		}
	}
	if len(names) == 0 {
		return "no arguments"
	}
	return strings.Join(names, " ")
}

func commandLong(spec *command) string {
	text := spec.Long
	if text == "" {
		text = spec.Short
	}
	var b strings.Builder
	b.WriteString(text)
	for _, a := range spec.Args {
		if a.Help != "" {
			fmt.Fprintf(&b, "\n  <%s>  %s", a.Name, a.Help)
		}
	}
	return b.String()
}

func commandExamples(spec *command) string {
	var lines []string
	for _, e := range spec.Examples {
		lines = append(lines, "  abcli "+e)
	}
	return strings.Join(lines, "\n")
}

// apiLevel is the access level of a raw API request by its method.
func apiLevel(method string) string {
	switch strings.ToUpper(method) {
	case "GET", "HEAD":
		return LevelRead
	case "DELETE":
		return LevelDelete
	}
	return LevelWrite
}

// hostedHelp reports whether args only ask for help, which any tool may show.
func hostedHelp(args []string) bool {
	return len(args) == 0 || slices.Contains(args, "--help") || slices.Contains(args, "-h") || args[0] == "help"
}
