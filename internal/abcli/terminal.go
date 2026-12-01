package abcli

import (
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/spf13/cobra"
)

// NewTerminalCommand builds Cobra's command tree from the same catalog used by MCP.
func NewTerminalCommand(version, origin, key string) (*cobra.Command, error) {
	commands, err := loadCatalog()
	if err != nil {
		return nil, err
	}
	root := &cobra.Command{
		Use:           "abcli <resource> <action>",
		Short:         "Work with Angelbase from the terminal",
		Long:          "Work with Angelbase using a namespace API key.\n\nSet ANGELBASE_API_KEY to authenticate. ANGELBASE_URL defaults to " + DefaultOrigin + ".",
		Example:       "  abcli services list --per-page 20\n  abcli help services deploy\n  abcli completion zsh",
		Version:       version,
		Args:          terminalArgs(cobra.NoArgs),
		RunE:          showHelp,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.SetVersionTemplate("{{.Version}}\n")
	root.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		return usage("%s\nRun %q for help.", err, cmd.CommandPath()+" --help")
	})
	resources := map[string]*cobra.Command{}
	for _, name := range slices.Sorted(maps.Keys(commands)) {
		spec := commands[name]
		resource, action, _ := strings.Cut(name, " ")
		group := resources[resource]
		if group == nil {
			group = &cobra.Command{
				Use: resource, Short: "Commands for " + strings.ReplaceAll(resource, "-", " "),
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
				client, err := NewClient(origin, key, "", nil)
				if err != nil {
					return usage("%s", err)
				}
				result, err := spec.run(cmd.Context(), args, client, cmd.Flags(), Options{Stdin: cmd.InOrStdin()})
				if err != nil {
					return err
				}
				defer result.Body.Close()
				_, err = io.Copy(cmd.OutOrStdout(), result.Body)
				return err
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
			fmt.Fprint(&detail, "\nThe namespace comes from the API key.")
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
