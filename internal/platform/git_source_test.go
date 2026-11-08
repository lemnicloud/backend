package platform

import (
	"strings"
	"testing"

	"ganigeorgiev.com/pocketbase/pocketbase/core"

	"angelcloud/backend/api"
)

func gitSecret(t *testing.T, app core.App, namespace, name, kind string, fields map[string]any) *core.Record {
	t.Helper()
	all := map[string]any{"namespace": namespace, "name": name, "kind": kind}
	for k, v := range fields {
		all[k] = v
	}
	return mustCreate(t, app, "secrets", all)
}

func TestServiceGitSecret(t *testing.T) {
	app, svc, _ := domainFixture(t)
	ns := svc.GetString("namespace")
	https := gitSecret(t, app, ns, "GitHub", secretGitHTTPS, map[string]any{"username": "erin", "password": "ghp_token"})
	private, _ := testSSHKey(t, "hunter22")
	sshKey := gitSecret(t, app, ns, "Deploy", secretGitSSH, map[string]any{"private_key": private, "passphrase": "hunter22"})
	stranger, _ := newUser(t, app, "stranger")
	theirs := gitSecret(t, app, mustFirst(t, app, "namespaces", "personal_for", stranger.Id).Id, "Theirs", secretGitHTTPS, map[string]any{"password": "x"})

	save := func(repo, secret string) error {
		t.Helper()
		s, _ := app.FindRecordById("services", svc.Id)
		s.Set("repo_url", repo)
		s.Set("git_secret", secret)
		return app.Save(s)
	}
	for _, c := range []struct {
		repo, secret, want string
	}{
		{"https://git.example.com/a/b.git", https.Id, ""},
		{"https://git.example.com/a/b.git", "", ""},
		{"git@git.example.com:a/b.git", sshKey.Id, ""},
		{"git@git.example.com:a/b.git", "", "needs a Git over SSH secret"},
		{"git@git.example.com:a/b.git", https.Id, "needs a Git over SSH secret"},
		{"https://git.example.com/a/b.git", sshKey.Id, "needs a Git over HTTPS secret"},
		{"https://git.example.com/a/b.git", theirs.Id, "in this namespace"},
		{"https://erin:tok@git.example.com/a/b.git", "", "Take the username and password out"},
	} {
		err := save(c.repo, c.secret)
		if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s with %q: %v, want %q", c.repo, c.secret, err, c.want)
		}
	}

	// The checkout gets the secret's values, and an SSH key without its passphrase.
	if err := save("https://git.example.com/a/b.git", https.Id); err != nil {
		t.Fatal(err)
	}
	s, _ := app.FindRecordById("services", svc.Id)
	var rel api.Release
	if err := gitCredentials(app, s, &rel); err != nil || rel.GitUsername != "erin" || rel.GitPassword != "ghp_token" || rel.GitSSHKey != "" {
		t.Fatalf("https credentials = %+v, %v", rel, err)
	}
	if err := save("git@git.example.com:a/b.git", sshKey.Id); err != nil {
		t.Fatal(err)
	}
	s, _ = app.FindRecordById("services", svc.Id)
	rel = api.Release{}
	if err := gitCredentials(app, s, &rel); err != nil || !strings.Contains(rel.GitSSHKey, "OPENSSH PRIVATE KEY") {
		t.Fatalf("ssh key: %v", err)
	}
	if _, _, err := sshKey2(rel.GitSSHKey); err != nil {
		t.Fatalf("the runner's key needs a passphrase: %v", err)
	}

	// Deleting a secret leaves the service without one, and then SSH can't be saved again.
	if err := app.Delete(sshKey); err != nil {
		t.Fatal(err)
	}
	s, _ = app.FindRecordById("services", svc.Id)
	if s.GetString("git_secret") != "" {
		t.Fatalf("git_secret = %q after its secret was deleted", s.GetString("git_secret"))
	}
}

// sshKey2 opens a private key with no passphrase.
func sshKey2(private string) (string, string, error) { return sshKey(private, "") }
