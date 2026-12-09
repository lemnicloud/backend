package abcli

import (
	"fmt"
	"strings"
)

// githubConnection is one namespace GitHub App authorization, as the connections route
// returns it. Tokens are never part of the response.
type githubConnection struct {
	ID           string `json:"id"`
	AccountLogin string `json:"account_login"`
	AccountType  string `json:"account_type"`
	Live         bool   `json:"live"`
	Revoked      bool   `json:"revoked"`
}

type githubConnectionsResponse struct {
	Available  bool               `json:"available"`
	InstallURL string             `json:"install_url"`
	Items      []githubConnection `json:"items"`
}

// githubRepository is one repository an installation can read.
type githubRepository struct {
	ID            string `json:"id"`
	FullName      string `json:"full_name"`
	Private       bool   `json:"private"`
	DefaultBranch string `json:"default_branch"`
}

type githubInstallation struct {
	ID           string             `json:"id"`
	AccountLogin string             `json:"account_login"`
	AccountType  string             `json:"account_type"`
	Truncated    bool               `json:"truncated"`
	Repositories []githubRepository `json:"repositories"`
}

type githubRepositoriesResponse struct {
	Installations []githubInstallation `json:"installations"`
}

type githubRefsResponse struct {
	DefaultBranch string   `json:"default_branch"`
	Branches      []string `json:"branches"`
	Tags          []string `json:"tags"`
	Truncated     bool     `json:"truncated"`
}

// githubRepositorySelection is a repository resolved from a full name or repository ID.
type githubRepositorySelection struct {
	Installation string
	ID           string
}

func init() {
	addNoun(noun{Name: "github", Short: "Use the namespace's GitHub App repositories", Group: "services"})

	addCommand(&command{
		Noun: "github", Verb: "connections", Short: "List the namespace's GitHub connections",
		Long:     "List the GitHub accounts connected to this namespace, whether each is live, and whether GitHub is configured on this platform.",
		Examples: []string{"github connections"},
		Intents:  []string{"github", "connection", "connected", "app"},
		Run:      githubConnections,
	})
	addCommand(&command{
		Noun: "github", Verb: "repositories", Short: "List GitHub repositories the namespace can deploy", Level: LevelWrite,
		Long:     "List the repositories the namespace's GitHub App connections can read. Needs a Read + Write key.",
		Examples: []string{"github repositories"},
		Intents:  []string{"github", "repos", "repositories"},
		Run:      githubRepositories,
	})
	addCommand(&command{
		Noun: "github", Verb: "refs", Short: "List a GitHub repository's branches and tags", Level: LevelWrite,
		Long:     "List a repository's default branch, branches and tags. Needs a Read + Write key, like listing repositories.",
		Args:     []arg{{Name: "repository", Help: "Repository as owner/name or numeric ID. abcli github repositories shows them."}},
		Examples: []string{"github refs acme/web", "github refs 456"},
		Intents:  []string{"github", "branch", "branches", "tag", "tags", "ref"},
		Run:      githubRefs,
	})
}

func githubConnections(x *ctx) error {
	ns, err := x.namespace()
	if err != nil {
		return err
	}
	raw, err := x.get("/api/namespaces/"+pathID(ns)+"/github/connections", nil)
	if err != nil {
		return err
	}
	var response githubConnectionsResponse
	if err := decode(raw, &response); err != nil {
		return err
	}
	if len(response.Items) == 0 {
		done := "No GitHub account is connected. Connect one in Settings → Integrations."
		if !response.Available {
			done = "GitHub isn't configured on this platform yet. Ask the operator to finish the GitHub App setup."
		}
		return x.print(raw, view{Done: done})
	}
	return x.print(raw, view{Columns: []string{"id", "account_login", "account_type", "live", "revoked"}})
}

func githubRepositories(x *ctx) error {
	response, err := x.githubRepositoryList()
	if err != nil {
		return err
	}
	rows := githubRepositoryRows(response)
	if len(rows) == 0 {
		return x.printValue(rows, view{Done: "No GitHub repositories are available. Connect GitHub in Settings → Integrations and install the App on the repository's account."})
	}
	return x.printValue(rows, view{Columns: []string{"account", "installation", "id", "full_name", "private", "default_branch", "truncated"}})
}

func githubRefs(x *ctx) error {
	selection, err := x.githubRepository(x.arg(0))
	if err != nil {
		return err
	}
	ns, err := x.namespace()
	if err != nil {
		return err
	}
	raw, err := x.get("/api/namespaces/"+pathID(ns)+"/github/repositories/"+pathID(selection.ID)+"/refs", nil)
	if err != nil {
		return err
	}
	var response githubRefsResponse
	if err := decode(raw, &response); err != nil {
		return err
	}
	return x.printValue(response, view{})
}

// githubRepositoryList reads the namespace's repositories from the GitHub route.
func (x *ctx) githubRepositoryList() (githubRepositoriesResponse, error) {
	ns, err := x.namespace()
	if err != nil {
		return githubRepositoriesResponse{}, err
	}
	raw, err := x.get("/api/namespaces/"+pathID(ns)+"/github/repositories", nil)
	if err != nil {
		return githubRepositoriesResponse{}, err
	}
	var response githubRepositoriesResponse
	if err := decode(raw, &response); err != nil {
		return githubRepositoriesResponse{}, err
	}
	return response, nil
}

// githubRepositoryRows flattens installations into one row per repository for output.
func githubRepositoryRows(response githubRepositoriesResponse) []map[string]any {
	rows := make([]map[string]any, 0)
	for _, installation := range response.Installations {
		for _, repository := range installation.Repositories {
			rows = append(rows, map[string]any{
				"account":        installation.AccountLogin,
				"installation":   installation.ID,
				"id":             repository.ID,
				"full_name":      repository.FullName,
				"private":        repository.Private,
				"default_branch": repository.DefaultBranch,
				"truncated":      installation.Truncated,
			})
		}
	}
	return rows
}

// githubRepository resolves a full name or numeric ID through the namespace's repository
// list. The backend checks the same list again when the service is saved.
func (x *ctx) githubRepository(value string) (githubRepositorySelection, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return githubRepositorySelection{}, usage("name a GitHub repository as owner/name or a repository ID")
	}
	response, err := x.githubRepositoryList()
	if err != nil {
		return githubRepositorySelection{}, err
	}
	numeric := isDigits(value)
	for _, installation := range response.Installations {
		for _, repository := range installation.Repositories {
			if (numeric && repository.ID == value) || (!numeric && strings.EqualFold(repository.FullName, value)) {
				return githubRepositorySelection{Installation: installation.ID, ID: repository.ID}, nil
			}
		}
	}
	if len(response.Installations) == 0 {
		return githubRepositorySelection{}, fmt.Errorf("no GitHub repositories are available. Connect GitHub in Settings → Integrations and install the App on the repository's account")
	}
	return githubRepositorySelection{}, fmt.Errorf("GitHub repository %q isn't available to this namespace. Run abcli github repositories, or install the App on that repository", value)
}

// isDigits reports whether value is a non-empty decimal number.
func isDigits(value string) bool {
	if value == "" {
		return false
	}
	for _, r := range value {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
