package platform

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"strings"
	"testing"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
	"golang.org/x/crypto/ssh"
)

func testSSHKey(t *testing.T, passphrase string) (private, fingerprint string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	var block *pem.Block
	if passphrase == "" {
		block, err = ssh.MarshalPrivateKey(priv, "test")
	} else {
		block, err = ssh.MarshalPrivateKeyWithPassphrase(priv, "test", []byte(passphrase))
	}
	if err != nil {
		t.Fatal(err)
	}
	sshPub, _ := ssh.NewPublicKey(pub)
	return string(pem.EncodeToMemory(block)), ssh.FingerprintSHA256(sshPub)
}

func TestSecretsAPI(t *testing.T) {
	app, svc, _ := domainFixture(t)
	mustCreate(t, app, "platform_config", map[string]any{"key": storageDomainKey, "scope": "global", "value": "s3.test"})
	ns, _ := app.FindRecordById("namespaces", svc.GetString("namespace"))
	writer, err := app.FindRecordById("users", ns.GetStringSlice("writers")[0])
	if err != nil {
		t.Fatal(err)
	}
	token, _ := writer.NewAuthToken()
	stranger, _ := newUser(t, app, "stranger")
	strangerToken, _ := stranger.NewAuthToken()
	factory := func(testing.TB) *tests.TestApp { return app }
	url := "/api/namespaces/" + ns.Id + "/secrets"
	call := func(name, method, path, tok, body string, status int, want ...string) []byte {
		t.Helper()
		var got []byte
		(&tests.ApiScenario{
			Name: name, Method: method, URL: path, Body: strings.NewReader(body),
			Headers:         map[string]string{"Authorization": tok, "Content-Type": "application/json"},
			ExpectedStatus:  status,
			ExpectedContent: want,
			TestAppFactory:  factory, DisableTestAppCleanup: true,
			AfterTestFunc: func(t testing.TB, app *tests.TestApp, res *http.Response) {
				b := make([]byte, 1<<16)
				n, _ := res.Body.Read(b)
				got = b[:n]
			},
		}).Test(t)
		return got
	}

	call("https with a token", "POST", url, token, `{"kind":"git_https","name":"GitHub","username":"erin","password":"ghp_secret123"}`, 200, `"username":"erin"`, `"kind":"git_https"`)
	call("https with nothing", "POST", url, token, `{"kind":"git_https","name":"Empty"}`, 400, "username, a password, or both")
	call("a name in another case", "POST", url, token, `{"kind":"git_https","name":"github","password":"x"}`, 400, "already exists")
	call("https username with @", "POST", url, token, `{"kind":"git_https","name":"Bad","username":"a@b","password":"x"}`, 400, "without :, @")

	generated := call("ssh generated", "POST", url, token, `{"kind":"git_ssh","name":"Deploy key","generate":true}`, 200, `"public_key":"ssh-ed25519 `, `"fingerprint":"SHA256:`)
	if !strings.Contains(string(generated), "angelcloud "+ns.GetString("slug")+"/Deploy key") {
		t.Fatalf("generated key isn't named: %s", generated)
	}
	private, fingerprint := testSSHKey(t, "hunter22")
	pasted, _ := json.Marshal(map[string]any{"kind": "git_ssh", "name": "Mine", "private_key": private, "passphrase": "hunter22"})
	call("ssh pasted with its passphrase", "POST", url, token, string(pasted), 200, `"fingerprint":"`+fingerprint+`"`)
	wrong, _ := json.Marshal(map[string]any{"kind": "git_ssh", "name": "Wrong", "private_key": private, "passphrase": "nope"})
	call("ssh with the wrong passphrase", "POST", url, token, string(wrong), 400, "doesn't open this key")
	missing, _ := json.Marshal(map[string]any{"kind": "git_ssh", "name": "Missing", "private_key": private})
	call("ssh without its passphrase", "POST", url, token, string(missing), 400, "protected by a passphrase")
	plain, _ := testSSHKey(t, "")
	extra, _ := json.Marshal(map[string]any{"kind": "git_ssh", "name": "Extra", "private_key": plain, "passphrase": "x"})
	call("ssh with a passphrase it doesn't have", "POST", url, token, string(extra), 400, "has no passphrase")
	call("ssh garbage", "POST", url, token, `{"kind":"git_ssh","name":"Junk","private_key":"not a key"}`, 400, "OpenSSH or PEM")

	s3 := call("s3", "POST", url, token, `{"kind":"s3","name":"Laptop"}`, 200, `"access_key_id":"ac`, `"secret":"`)
	var created struct {
		ID     string `json:"id"`
		Secret string `json:"secret"`
	}
	_ = json.Unmarshal(s3, &created)

	list := call("list", "GET", url, token, "", 200, `"name":"GitHub"`, `"name":"Deploy key"`, `"name":"Laptop"`)
	for _, leaked := range []string{"ghp_secret123", "hunter22", "PRIVATE KEY", created.Secret, "_sealed"} {
		if strings.Contains(string(list), leaked) {
			t.Fatalf("the list shows %q", leaked)
		}
	}
	call("someone outside the namespace", "GET", url, strangerToken, "", 404, "Namespace not found")
	call("records API", "GET", "/api/collections/secrets/records", token, "", 403, `"status":403`)

	// Every value is sealed.
	rows, _ := app.FindAllRecords("secrets")
	for _, r := range rows {
		for _, column := range []string{"password_sealed", "private_key_sealed", "passphrase_sealed", "secret_sealed"} {
			if v := r.GetString(column); v != "" && !strings.HasPrefix(v, "v1:") {
				t.Fatalf("%s.%s isn't sealed", r.GetString("name"), column)
			}
		}
	}
	github, _ := app.FindFirstRecordByData("secrets", "name", "GitHub")
	if got := plainSecret(t, app, github, "password"); got != "ghp_secret123" {
		t.Fatalf("password = %q", got)
	}

	// Replacing a value keeps the rest; renaming keeps names unique.
	call("replace the password", "PATCH", url+"/"+github.Id, token, `{"password":"ghp_new"}`, 200, `"username":"erin"`)
	github, _ = app.FindRecordById("secrets", github.Id)
	if got := plainSecret(t, app, github, "password"); got != "ghp_new" {
		t.Fatalf("replaced password = %q", got)
	}
	call("rename onto another", "PATCH", url+"/"+github.Id, token, `{"name":"LAPTOP"}`, 400, "already exists")
	call("delete", "DELETE", url+"/"+created.ID, token, "", 204)
	if _, ok := (&Platform{app: app}).storageSecret("anything"); ok {
		t.Fatal("found an S3 key that doesn't exist")
	}
}

func plainSecret(t *testing.T, app core.App, r *core.Record, field string) string {
	t.Helper()
	v, err := sealedValue(app, r, field)
	if err != nil {
		t.Fatal(err)
	}
	return v
}
