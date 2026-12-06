package platform

import (
	"errors"
	"net/netip"

	"ganigeorgiev.com/pocketbase/dbx"
	validation "ganigeorgiev.com/pocketbase/ozzo-validation/v4"
	"ganigeorgiev.com/pocketbase/pocketbase/apis"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

// Ranges a network may use: RFC 1918, never the platform's 100.64.0.0/10.
var privateRanges = []netip.Prefix{
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
}

const (
	minNetworkBits = 8
	maxNetworkBits = 28
)

func (p *Platform) bindNetworks() {
	p.app.OnRecordCreate("networks").BindFunc(func(e *core.RecordEvent) error {
		// The VNI: one past the highest in use. The unique index catches a concurrent create.
		var max int
		_ = e.App.DB().NewQuery("SELECT COALESCE(MAX(vxlan_id), 0) FROM networks").Row(&max)
		e.Record.Set("vxlan_id", max+1)
		return e.Next()
	})

	p.app.OnRecordCreateRequest("networks").BindFunc(func(e *core.RecordRequestEvent) error {
		e.Record.Set("vxlan_id", 0)
		return e.Next()
	})

	p.app.OnRecordValidate("networks").BindFunc(func(e *core.RecordEvent) error {
		r := e.Record
		if !r.IsNew() {
			orig := r.Original()
			for _, f := range []string{"namespace", "name", "ip_range"} {
				if orig.GetString(f) != r.GetString(f) {
					return validation.Errors{f: validation.NewError("validation_immutable", "A network's name and IP range can't change. Create a new network instead.")}
				}
			}
			// A network made before regions takes its first service's region, once.
			if orig.GetString("region") != "" && orig.GetString("region") != r.GetString("region") {
				return validation.Errors{"region": validation.NewError("validation_immutable", "A network's region can't change. Create a new network instead.")}
			}
			return e.Next()
		}
		if region := findRegion(e.App, r.GetString("region")); region == nil || !region.GetBool("enabled") {
			return validation.Errors{"region": validation.NewError("validation_region", "Choose an available region.")}
		}
		if err := checkNetworkLimits(e.App, r); err != nil {
			return err
		}
		prefix, msg := parseNetworkRange(r.GetString("ip_range"))
		if msg != "" {
			return validation.Errors{"ip_range": validation.NewError("validation_ip_range", msg)}
		}
		others, err := e.App.FindAllRecords("networks", dbx.HashExp{"namespace": r.GetString("namespace")})
		if err != nil {
			return err
		}
		for _, o := range others {
			if o.Id == r.Id {
				continue
			}
			if op, err := netip.ParsePrefix(o.GetString("ip_range")); err == nil && op.Overlaps(prefix) {
				return validation.Errors{"ip_range": validation.NewError("validation_overlap", "Overlaps the "+o.GetString("name")+" network ("+op.String()+").")}
			}
		}
		return e.Next()
	})

	// Deleting a network out from under its services would silently detach them.
	p.app.OnRecordDeleteRequest("networks").BindFunc(func(e *core.RecordRequestEvent) error {
		if err := checkNetworkUnused(e.App, e.Record); err != nil {
			return apis.NewBadRequestError(err.Error(), nil)
		}
		return e.Next()
	})
	p.app.OnRecordDelete("networks").BindFunc(func(e *core.RecordEvent) error {
		if err := checkNetworkUnused(e.App, e.Record); err != nil {
			return err
		}
		return e.Next()
	})
}

func checkNetworkUnused(app core.App, network *core.Record) error {
	n, err := app.CountRecords("services", dbx.HashExp{"network": network.Id})
	if err != nil {
		return err
	}
	if n > 0 {
		return errors.New("Move or delete the services in this network first.")
	}
	// Cells of a service that just left keep their address until they've stopped.
	if n, err = app.CountRecords("cells", dbx.HashExp{"network": network.Id}); err != nil {
		return err
	}
	if n > 0 {
		return errors.New("Services are still leaving this network. Try again in a minute.")
	}
	return nil
}

// parseNetworkRange checks a network's IP range and explains what's wrong with it.
func parseNetworkRange(s string) (netip.Prefix, string) {
	prefix, err := netip.ParsePrefix(s)
	if err != nil || !prefix.Addr().Is4() {
		return prefix, "Use an IPv4 range in CIDR notation, for example 10.10.0.0/16."
	}
	if prefix.Masked() != prefix {
		return prefix, "Use the range's first address: " + prefix.Masked().String() + "."
	}
	if prefix.Bits() < minNetworkBits || prefix.Bits() > maxNetworkBits {
		return prefix, "Use a range between /8 and /28."
	}
	for _, r := range privateRanges {
		if r.Contains(prefix.Addr()) && prefix.Bits() >= r.Bits() {
			return prefix, ""
		}
	}
	return prefix, "Use a private range: 10.0.0.0/8, 172.16.0.0/12 or 192.168.0.0/16."
}

// allocateAddress picks the lowest free address in a network for a new cell. The first two
// addresses (the network's own and one kept for a future gateway) and the last are never used.
func allocateAddress(app core.App, network *core.Record) (string, error) {
	prefix, err := netip.ParsePrefix(network.GetString("ip_range"))
	if err != nil {
		return "", err
	}
	cells, err := app.FindAllRecords("cells", dbx.HashExp{"network": network.Id})
	if err != nil {
		return "", err
	}
	used := map[string]bool{}
	for _, c := range cells {
		used[c.GetString("network_address")] = true
	}
	last := lastAddr(prefix)
	for a := prefix.Addr().Next().Next(); a.IsValid() && a.Less(last); a = a.Next() {
		if !used[a.String()] {
			return a.String(), nil
		}
	}
	return "", errors.New("the network " + network.GetString("name") + " has no free addresses")
}

func lastAddr(p netip.Prefix) netip.Addr {
	b := p.Addr().As4()
	host := uint32(1)<<(32-p.Bits()) - 1
	v := uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3]) | host
	return netip.AddrFrom4([4]byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)})
}
