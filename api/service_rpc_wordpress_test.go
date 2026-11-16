package api

import (
	"os"
	"testing"
)

func TestCatalogWordPressDescriptor(t *testing.T) {
	raw, err := os.ReadFile("../../runtime-assets/catalog/wordpress/rootfs/usr/local/share/angelcloud/wordpress/descriptor.json")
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
