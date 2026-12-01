package abcli

import (
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/spf13/cobra"
)

var terminalResources = map[string]struct{ group, description string }{
	"services":    {"services", "Create services, deploy changes, and read build logs"},
	"deployments": {"services", "Track deployment status and events"},
	"releases":    {"services", "Inspect built releases and their source revisions"},

	"domains":            {"infrastructure", "Configure custom domains, redirects, and TLS"},
	"networks":           {"infrastructure", "Create and manage private networks"},
	"service-routes":     {"infrastructure", "Route URL paths to service ports"},
	"volumes":            {"infrastructure", "Manage persistent storage and service mounts"},
	"snapshots":          {"infrastructure", "Capture and restore volume snapshots"},
	"backup-connections": {"infrastructure", "Inspect or remove Google Drive backup connections"},

	"operations":     {"automation", "Inspect and invoke operations exposed by a service"},
	"operation-runs": {"automation", "Inspect operation run status and results"},
	"scheduled-jobs": {"automation", "Schedule volume snapshots and backup exports"},
	"webhooks":       {"automation", "Configure deploy triggers and inspect webhook deliveries"},

	"namespaces":        {"account", "Inspect namespace usage, activity, and latest deployments"},
	"namespace-members": {"account", "Manage namespace members and their roles"},
	"secrets":           {"account", "Manage Git and S3 credentials"},
	"platform":          {"account", "Look up runtimes, tiers, and platform information"},
}

// NewTerminalCommand builds Cobra's command tree from the same catalog used by MCP.
func NewTerminalCommand(version, origin, key, namespace string) (*cobra.Command, error) {
	catalog, err := loadCatalog()
	if err != nil {
		return nil, err
	}
	root := &cobra.Command{
		Use:           "abcli <resource> <action>",
		Short:         "Manage your Angelbase namespaces from the terminal",
		Long:          "Deploy services, manage infrastructure, and inspect activity in your Angelbase namespaces.\n\nRun abcli login or set ANGELBASE_API_KEY to authenticate. ANGELBASE_URL defaults to " + DefaultOrigin + ".\nA user API key can reach several namespaces: choose one with --namespace or " + NamespaceEnv + ".\nOutput is human-readable by default. Use --format or " + FormatEnv + " for json, yaml, or toon.",
		Example:       "  abcli services list --per-page 20\n  abcli namespaces latest-deployments --namespace acme\n  abcli help services deploy",
		Version:       version,
		Args:          terminalArgs(cobra.NoArgs),
		RunE:          showHelp,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.AddGroup(
		&cobra.Group{ID: "services", Title: "Services and deployments"},
		&cobra.Group{ID: "infrastructure", Title: "Networking and storage"},
		&cobra.Group{ID: "automation", Title: "Automation and app operations"},
		&cobra.Group{ID: "account", Title: "Namespace and platform"},
		&cobra.Group{ID: "cli", Title: "CLI tools"},
	)
	root.AddCommand(updateCommand(origin), loginCommand(origin), logoutCommand(origin))
	root.SetHelpCommandGroupID("cli")
	root.SetCompletionCommandGroupID("cli")
	root.SetVersionTemplate("{{.Version}}\n")
	format := os.Getenv(FormatEnv)
	if format == "" {
		format = FormatHuman
	}
	root.PersistentFlags().StringVar(&format, "format", format, "Output format: human, json, yaml, or toon. "+FormatEnv+" sets the default.")
	root.RegisterFlagCompletionFunc("format", cobra.FixedCompletions(outputFormats, cobra.ShellCompDirectiveNoFileComp))
	root.PersistentFlags().StringVar(&namespace, "namespace", namespace, namespaceUsage+" "+NamespaceEnv+" sets the default.")
	root.RegisterFlagCompletionFunc("namespace", cobra.NoFileCompletions)
	root.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		return usage("%s\nRun %q for help.", err, cmd.CommandPath()+" --help")
	})
	resources := map[string]*cobra.Command{}
	for _, name := range slices.Sorted(maps.Keys(catalog.commands)) {
		spec := catalog.commands[name]
		resource, action, _ := strings.Cut(name, " ")
		group := resources[resource]
		if group == nil {
			info := terminalResources[resource]
			group = &cobra.Command{
				Use: resource, Short: info.description, GroupID: info.group,
				Args: terminalArgs(cobra.NoArgs), RunE: showHelp,
			}
			root.AddCommand(group)
			resources[resource] = group
		}
		use, detail, argCount := spec.terminalHelp(action)
		leaf := &cobra.Command{
			Use: use, Short: spec.Summary, Long: detail,
			Args:              terminalArgs(cobra.ExactArgs(argCount)),
			ValidArgsFunction: cobra.NoFileCompletions,
			RunE: func(cmd *cobra.Command, args []string) error {
				if err := checkFormat(format); err != nil {
					if !cmd.Flags().Changed("format") {
						return usage("%s must be one of %s", FormatEnv, strings.Join(outputFormats, ", "))
					}
					return err
				}
				credential, err := terminalCredential(cmd.Context(), origin, key)
				if err != nil {
					return err
				}
				client, err := NewClient(origin, credential, "", nil)
				if err != nil {
					return usage("%s", err)
				}
				client = client.WithNamespace(namespace)
				result, err := spec.run(cmd.Context(), args, client, cmd.Flags(), Options{Stdin: cmd.InOrStdin(), Format: format})
				if err != nil {
					return err
				}
				return Render(cmd.OutOrStdout(), result, format, terminalWidth())
			},
		}
		spec.bindFlags(leaf.Flags(), true)
		group.AddCommand(leaf)
	}
	return root, nil
}

func terminalArgs(validate cobra.PositionalArgs) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		if err := validate(cmd, args); err != nil {
			return usage("%s\nRun %q for help.", err, cmd.CommandPath()+" --help")
		}
		return nil
	}
}

func showHelp(cmd *cobra.Command, _ []string) error { return cmd.Help() }

func (cmd command) terminalHelp(action string) (use, description string, argCount int) {
	use = action
	var detail strings.Builder
	text := cmd.Description
	if text == "" {
		text = cmd.Summary
	}
	fmt.Fprintf(&detail, "%s\n\nAPI: %s %s\nAccess: %s", text, cmd.Method, cmd.Path, cmd.Level)
	for _, param := range cmd.PathArgs {
		if param.Ref == "NamespaceId" {
			fmt.Fprint(&detail, "\nThe namespace comes from --namespace, "+NamespaceEnv+", or the API key.")
			continue
		}
		use += " <" + param.Name + ">"
		argCount++
		if param.Description != "" {
			fmt.Fprintf(&detail, "\n  <%s>  %s", param.Name, param.Description)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(cmd.BodyFields)) {
		if field := cmd.BodyFields[name]; field.scalar() == "" {
			fmt.Fprintf(&detail, "\n  %s via --data  %s", name, field.Description)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(cmd.Files)) {
		fmt.Fprintf(&detail, "\n  --file %s=path  %s", name, cmd.Files[name].Description)
	}
	return use, detail.String(), argCount
}
