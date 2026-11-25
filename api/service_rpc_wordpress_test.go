package api

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestCatalogWordPressDescriptor(t *testing.T) {
	raw, err := os.ReadFile("../../runtimes/catalog/wordpress/rootfs/usr/local/share/angelcloud/wordpress/descriptor.json")
	if os.IsNotExist(err) {
		t.Skip("WordPress catalog not available")
	}
	if err != nil {
		t.Fatal(err)
	}
	var d RPCDescriptor
	if err = DecodeRPC(raw, &d); err != nil {
		t.Fatal(err)
	}
	if err = d.Validate(); err != nil {
		t.Fatal(err)
	}
	if RPCDescriptorFromProto(d.Proto()).Hash() != d.Hash() {
		t.Fatal("descriptor changed in transport")
	}
	upgrade := d.Operations["database.upgrade"]
	if upgrade.PostInstall || len(upgrade.Fields) != 0 || upgrade.ValidateValues(map[string]any{}) != nil {
		t.Fatal("database upgrade must be a no-field manual action")
	}
	if !d.Operations["site.install"].PostInstall || d.Operations["dashboard.open"].Link.Path != "/wp-admin/" {
		t.Fatal("post-install flow missing")
	}
}

// Exercise actual PHP prefill data and the shared Lua JSON transport against
// the per-field validation used at the runner's read boundary. Direct adapter
// tests alone do not catch required empty strings being rejected by the runner.
func TestCatalogWordPressConnectionPrefill(t *testing.T) {
	php, err := exec.LookPath("php")
	if err != nil {
		t.Skip("PHP unavailable")
	}
	lua, err := exec.LookPath("lua")
	if err != nil {
		t.Skip("Lua unavailable")
	}
	catalog, err := filepath.Abs("../../runtimes/catalog")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(catalog, "wordpress/rootfs/usr/local/share/angelcloud/wordpress/descriptor.json"))
	if os.IsNotExist(err) {
		t.Skip("WordPress catalog unavailable")
	}
	if err != nil {
		t.Fatal(err)
	}
	var descriptor RPCDescriptor
	if err := DecodeRPC(raw, &descriptor); err != nil {
		t.Fatal(err)
	}
	op := descriptor.Operations["site.configure"]
	if op == nil || !op.Read {
		t.Fatal("connection prefill missing")
	}
	common, err := os.ReadFile(filepath.Join(catalog, "wordpress/rootfs/usr/local/share/angelcloud/wordpress/common.php"))
	if err != nil {
		t.Fatal(err)
	}
	for _, saved := range []bool{false, true} {
		name := "fresh"
		if saved {
			name = "configured"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			pathLiteral, _ := json.Marshal(dir)
			helper := filepath.Join(dir, "common.php")
			source := strings.Replace(string(common), "const AC_CONTENT = '/srv/wp-content';", "const AC_CONTENT = "+string(pathLiteral)+";", 1)
			if err := os.WriteFile(helper, []byte(source), 0600); err != nil {
				t.Fatal(err)
			}
			if saved {
				settings := map[string]any{"format": 1, "database": "mariadb.default.internal:3306", "database_name": "wordpress", "database_user": "wordpress", "database_password": "private-database-canary", "site_url": "https://blog.example.test", "salts": map[string]string{"AUTH_KEY": "private-salt-canary"}}
				body, _ := json.Marshal(settings)
				if err := os.WriteFile(filepath.Join(dir, ".angelcloud-wordpress.json"), body, 0600); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.Command(php, "-r", "require $argv[1]; echo json_encode(ac_connection_read());", helper)
			for _, env := range os.Environ() {
				if !strings.HasPrefix(env, "WORDPRESS_") {
					cmd.Env = append(cmd.Env, env)
				}
			}
			body, err := cmd.Output()
			if err != nil {
				t.Fatal(err)
			}
			lib := filepath.Join(catalog, "base-15-1-r7/rootfs/usr/local/share/angelcloud/lua/?.lua")
			libLiteral, _ := json.Marshal(lib)
			transport := exec.Command(lua, "-e", "package.path="+string(libLiteral)+"..';'..package.path; local r=require('angelcloud.rpc'); io.write(r.json.encode(r.decode(io.read('*a'))))")
			transport.Stdin = bytes.NewReader(body)
			body, err = transport.Output()
			if err != nil {
				t.Fatal(err)
			}
			var read RPCRead
			if err := DecodeRPC(body, &read); err != nil || read.Protocol != 1 || read.Values == nil {
				t.Fatalf("invalid prefill envelope: %v", err)
			}
			if strings.Contains(string(body), "private-") {
				t.Fatal("prefill disclosed a credential or salt")
			}
			want := 0
			if saved {
				want = 3
			}
			if len(read.Values) != want {
				t.Fatalf("prefill fields = %d, want %d", len(read.Values), want)
			}
			if err := read.Validate(op); err != nil {
				t.Fatalf("runner would reject prefill: %v", err)
			}
			addressCmd := exec.Command(php, "-r", "require $argv[1]; echo json_encode(ac_address_read());", helper)
			addressCmd.Env = cmd.Env
			body, err = addressCmd.Output()
			if err != nil {
				t.Fatal(err)
			}
			addressTransport := exec.Command(lua, transport.Args[1:]...)
			addressTransport.Stdin = bytes.NewReader(body)
			body, err = addressTransport.Output()
			if err != nil {
				t.Fatal(err)
			}
			var address RPCRead
			if err := DecodeRPC(body, &address); err != nil || address.Values == nil {
				t.Fatalf("invalid address prefill: %v", err)
			}
			for _, key := range []string{"site.install", "site.settings"} {
				if err := address.Validate(descriptor.Operations[key]); err != nil {
					t.Fatalf("runner would reject %s address prefill: %v", key, err)
				}
			}
			if saved && address.Values["site_url"] != "https://blog.example.test" || !saved && len(address.Values) != 0 {
				t.Fatal("saved address/default precedence changed")
			}
		})
	}
}
