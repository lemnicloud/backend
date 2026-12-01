package platform

import (
	"net/http"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

func bindOAuthConnections(se *core.ServeEvent) {
	r := newRoutes(se)
	r.GET("/api/account/connected-apps", connectedApps, userOnly())
	r.DELETE("/api/account/connected-apps/{connection}", revokeConnectedApp, userOnly())
	r.DELETE("/api/account/connected-apps/{connection}/sessions/{session}", revokeConnectedSession, userOnly())
}

type connectedSession struct {
	ID       string `json:"id"`
	Created  string `json:"created"`
	LastUsed string `json:"last_used_at"`
}

type connectedApp struct {
	ID         string             `json:"id"`
	Name       string             `json:"name"`
	Disabled   bool               `json:"disabled"`
	Scopes     []string           `json:"scopes"`
	Resources  []string           `json:"resources"`
	Level      string             `json:"level,omitempty"`
	Namespaces []string           `json:"namespaces,omitempty"`
	All        bool               `json:"all_namespaces,omitempty"`
	Sessions   []connectedSession `json:"sessions"`
}

func connectedApps(e *core.RequestEvent) error {
	e.Response.Header().Set("Cache-Control", "no-store")
	records, err := e.App.FindAllRecords("oauth_connections", dbx.HashExp{"user": e.Auth.Id, "revoked": false})
	if err != nil {
		return err
	}
	out := make([]connectedApp, 0, len(records))
	for _, record := range records {
		client, err := e.App.FindRecordById("oauth_clients", record.GetString("client"))
		if err != nil {
			return err
		}
		app := connectedApp{ID: record.Id, Name: client.GetString("name"), Disabled: client.GetBool("disabled")}
		if err := record.UnmarshalJSONField("scopes", &app.Scopes); err != nil {
			return err
		}
		if err := record.UnmarshalJSONField("resources", &app.Resources); err != nil {
			return err
		}
		if id := record.GetString("key"); id != "" {
			key, err := e.App.FindRecordById(apiKeysCollection, id)
			if err != nil {
				return err
			}
			app.Level, app.All = oauthLevel(app.Scopes), key.GetBool("all_namespaces")
			for _, id := range key.GetStringSlice("namespaces") {
				if ns, err := e.App.FindRecordById("namespaces", id); err == nil {
					app.Namespaces = append(app.Namespaces, ns.GetString("slug"))
				}
			}
			sessions, err := e.App.FindAllRecords("oauth_sessions", dbx.HashExp{"connection": record.Id, "revoked": false})
			if err != nil {
				return err
			}
			for _, session := range sessions {
				if last := session.GetString("last_used_at"); last != "" {
					app.Sessions = append(app.Sessions, connectedSession{session.Id, session.GetString("created"), last})
				}
			}
		}
		out = append(out, app)
	}
	return e.JSON(http.StatusOK, out)
}

func ownedOAuthConnection(e *core.RequestEvent, app core.App) (*core.Record, error) {
	conn, err := app.FindRecordById("oauth_connections", e.Request.PathValue("connection"))
	if err != nil || conn.GetString("user") != e.Auth.Id || conn.GetBool("revoked") {
		return nil, e.NotFoundError("Connection not found.", nil)
	}
	return conn, nil
}

func revokeConnectedApp(e *core.RequestEvent) error {
	err := e.App.RunInTransaction(func(tx core.App) error {
		conn, err := ownedOAuthConnection(e, tx)
		if err != nil {
			return err
		}
		keyID := conn.GetString("key")
		if err := tx.Delete(conn); err != nil {
			return err
		}
		if keyID == "" {
			return nil
		}
		key, err := tx.FindRecordById(apiKeysCollection, keyID)
		if err != nil {
			return err
		}
		return tx.Delete(key)
	})
	if err != nil {
		return err
	}
	return e.NoContent(http.StatusNoContent)
}

func revokeConnectedSession(e *core.RequestEvent) error {
	err := e.App.RunInTransaction(func(tx core.App) error {
		conn, err := ownedOAuthConnection(e, tx)
		if err != nil {
			return err
		}
		session, err := tx.FindRecordById("oauth_sessions", e.Request.PathValue("session"))
		if err != nil || session.GetString("connection") != conn.Id {
			return e.NotFoundError("Session not found.", nil)
		}
		session.Set("revoked", true)
		return tx.Save(session)
	})
	if err != nil {
		return err
	}
	return e.NoContent(http.StatusNoContent)
}
