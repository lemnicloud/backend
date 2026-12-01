package pbauth

import (
	"encoding/json"
	"strings"
	"time"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

type Access struct {
	UserID, ClientID, ConnectionID, SessionID, KeyID string
	Scopes                                           []string
	Constraints                                      json.RawMessage
}

// Access validates a bearer token for exactly the requested resource.
func (p *Provider) Access(app core.App, raw, resource string) (Access, error) {
	if !strings.HasPrefix(raw, "ac_oat_") {
		return Access{}, invalidGrant
	}
	key, err := digestKey(app)
	if err != nil {
		return Access{}, err
	}
	token, err := findToken(app, key, raw)
	if err != nil {
		return Access{}, err
	}
	if token.GetBool("spent") || !token.GetDateTime("expires").Time().After(time.Now()) {
		return Access{}, invalidGrant
	}
	session, err := app.FindRecordById(sessionCollection, token.GetString("session"))
	if err != nil {
		return Access{}, err
	}
	conn, err := app.FindRecordById(connectionCollection, session.GetString("connection"))
	if err != nil {
		return Access{}, err
	}
	client, err := app.FindRecordById(clientCollection, conn.GetString("client"))
	if err != nil {
		return Access{}, err
	}
	if client.GetBool("disabled") {
		return Access{}, invalidGrant
	}
	session, conn, err = p.liveSession(app, session.Id, client.Id)
	if err != nil {
		return Access{}, err
	}
	allowed, err := delegatedList(token, conn, client, "resources")
	if err != nil {
		return Access{}, err
	}
	if !containsResource(allowed, resource) {
		return Access{}, invalidGrant
	}
	scopes, err := delegatedList(token, conn, client, "scopes")
	if err != nil || len(scopes) == 0 {
		return Access{}, invalidGrant
	}
	now := time.Now().UTC()
	if now.Sub(session.GetDateTime("last_used_at").Time()) >= time.Minute {
		if _, err := app.DB().Update(sessionCollection, dbx.Params{"last_used_at": now.Format("2006-01-02 15:04:05.000Z")},
			dbx.HashExp{"id": session.Id}).Execute(); err != nil {
			app.Logger().Warn("OAuth session last-use update failed", "session", session.Id)
		}
	}
	return Access{UserID: conn.GetString("user"), ClientID: client.Id, ConnectionID: conn.Id,
		SessionID: session.Id, KeyID: conn.GetString("key"), Scopes: scopes,
		Constraints: json.RawMessage(session.GetString("constraints"))}, nil
}

func containsResource(allowed []string, resource string) bool {
	for _, current := range allowed {
		if current == resource {
			return true
		}
	}
	return false
}
