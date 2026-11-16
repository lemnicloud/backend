package api

import (
	"errors"
	"net/url"
	"strings"
	"unicode/utf8"
)

func (o *RPCOperation) validatePresentation() error {
	if o.Type != "" && o.Type != "form" && o.Type != "message" {
		return errors.New("unsupported operation type")
	}
	if o.Type != "message" {
		if o.Link != nil {
			return errors.New("links require a message operation")
		}
		return nil
	}
	if o.Hidden || o.Read || o.Destructive || len(o.Fields) > 0 || len(o.FieldOrder) > 0 || o.SubmitLabel != "" {
		return errors.New("message operations cannot contain form or execution settings")
	}
	if o.Link == nil || o.Link.Label == "" || len(o.Link.Label) > 160 || !ValidRPCServicePath(o.Link.Path) {
		return errors.New("invalid message service link")
	}
	// Canonicalize absent inputs so descriptors keep the same hash through protobuf.
	o.Fields = map[string]*RPCField{}
	return nil
}

func ValidRPCServicePath(path string) bool {
	if path == "" || len(path) > 2048 || !utf8.ValidString(path) || !strings.HasPrefix(path, "/") {
		return false
	}
	decoded, err := url.PathUnescape(path)
	if err != nil || !utf8.ValidString(decoded) || strings.HasPrefix(decoded, "//") || strings.ContainsRune(decoded, 92) || strings.IndexFunc(decoded, func(r rune) bool { return r <= 0x20 || r == 0x7f }) >= 0 {
		return false
	}
	u, err := url.Parse(path)
	return err == nil && u.Scheme == "" && u.Host == "" && u.User == nil && u.Opaque == ""
}
