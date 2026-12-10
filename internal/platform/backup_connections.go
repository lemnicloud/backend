package platform

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"sync"
	"time"

	"angelcloud/backend/api"
	"angelcloud/backend/backup/googledrive"
	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/apis"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"golang.org/x/oauth2"
)

// Provider authentication is separate from the scheduler and archive lifecycle.
type backupProvider interface {
	Destination(core.App, *core.Record) (api.BackupDestination, error)
	FileURL(string) string
}

var backupProviders = map[string]backupProvider{"google_drive": googleBackupProvider{}}

type googleBackupProvider struct{}

func (googleBackupProvider) FileURL(id string) string {
	if !googledrive.ID.MatchString(id) {
		return ""
	}
	return "https://drive.google.com/file/d/" + id + "/view"
}

func (googleBackupProvider) Destination(app core.App, r *core.Record) (api.BackupDestination, error) {
	conf, err := googleBackupOAuth(app)
	if err != nil {
		return api.BackupDestination{}, err
	}
	token, err := sealedValue(app, r, "token")
	if err != nil || token == "" {
		return api.BackupDestination{}, googledrive.ErrReconnect
	}
	return api.BackupDestination{GoogleDrive: &api.GoogleDriveDestination{ClientID: conf.ClientID, ClientSecret: conf.ClientSecret, RefreshToken: token, FolderID: r.GetString("folder_id")}}, nil
}

const googleBackupConfigKey = "storage.export.google_drive"

type googleBackupSettings struct {
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	RedirectURL  string `json:"redirect_url"`
}

func parseGoogleBackupOAuth(raw string) (oauth2.Config, error) {
	var settings googleBackupSettings
	decodeErr := json.Unmarshal([]byte(raw), &settings)
	u, err := url.Parse(settings.RedirectURL)
	if decodeErr != nil || settings.ClientID == "" || settings.ClientSecret == "" || err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return oauth2.Config{}, apis.NewApiError(503, "Google Drive connections are not configured by the operator.", nil)
	}
	return googledrive.OAuthConfig(settings.ClientID, settings.ClientSecret, settings.RedirectURL), nil
}
func googleBackupOAuth(app core.App) (oauth2.Config, error) {
	return parseGoogleBackupOAuth(configRaw(app, googleBackupConfigKey))
}

type driveAuthorization struct {
	user, namespace, name, verifier string
	expires                         time.Time
}
type driveAuthorizations struct {
	sync.Mutex
	states map[string]driveAuthorization
}

func (p *Platform) bindBackupConnections(se *core.ServeEvent) {
	r := newRoutes(se)
	r.GET("/api/namespaces/{id}/backup-connections", p.listBackupConnections, readAccess(namespacePath("id")))
	// Connecting Google Drive is a browser sign-in.
	r.POST("/api/namespaces/{id}/backup-connections/google-drive", requireApproved(p.startGoogleBackupConnection), userOnly()).Bind(apis.BodyLimit(4096))
	r.POST("/api/backup-connections/google-drive/complete", requireApproved(p.completeGoogleBackupConnection), userOnly()).Bind(apis.BodyLimit(16384))
	r.DELETE("/api/namespaces/{id}/backup-connections/{connection}", requireApproved(p.deleteBackupConnection), deleteAccess(namespacePath("id")))
}
func backupConnectionView(r *core.Record) map[string]any {
	return map[string]any{"id": r.Id, "name": r.GetString("name"), "provider": r.GetString("provider"), "folder_id": r.GetString("folder_id"), "avatar_url": r.GetString("avatar_url")}
}
func (p *Platform) listBackupConnections(e *core.RequestEvent) error {
	ns, err := secretNamespace(e, "readers")
	if err != nil {
		return err
	}
	rows, err := e.App.FindAllRecords("backup_connections", dbx.HashExp{"namespace": ns.Id})
	if err != nil {
		return err
	}
	out := []map[string]any{}
	for _, r := range rows {
		p.backfillBackupAvatar(e.Request.Context(), e.App, r)
		out = append(out, backupConnectionView(r))
	}
	_, configErr := googleBackupOAuth(e.App)
	return e.JSON(200, map[string]any{"items": out, "google_drive_available": configErr == nil})
}

// backupAvatarAttempts throttles list-time backfills: a connection with no photo (or a
// failing Drive call) is retried at most hourly, not on every list request.
var backupAvatarAttempts = struct {
	sync.Mutex
	at map[string]time.Time
}{at: map[string]time.Time{}}

func backupAvatarAttemptDue(id string) bool {
	backupAvatarAttempts.Lock()
	defer backupAvatarAttempts.Unlock()
	if at, ok := backupAvatarAttempts.at[id]; ok && time.Since(at) < time.Hour {
		return false
	}
	backupAvatarAttempts.at[id] = time.Now()
	return true
}

// backfillBackupAvatar fills the picture for a connection made before the avatar field
// existed. The drive.file scope already allows the about endpoint; a failure leaves the
// Drive mark in place and is retried after the throttle window.
func (p *Platform) backfillBackupAvatar(ctx context.Context, app core.App, r *core.Record) {
	if r.GetString("provider") != "google_drive" || r.GetString("avatar_url") != "" {
		return
	}
	if !backupAvatarAttemptDue(r.Id) {
		return
	}
	conf, err := googleBackupOAuth(app)
	if err != nil {
		return
	}
	refresh, err := sealedValue(app, r, "token")
	if err != nil || refresh == "" {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	photo, err := googledrive.New(ctx, api.GoogleDriveDestination{ClientID: conf.ClientID, ClientSecret: conf.ClientSecret, RefreshToken: refresh}).UserPhoto(ctx)
	if err != nil || photo == "" {
		return
	}
	r.Set("avatar_url", photo)
	if err := app.SaveNoValidate(r); err != nil {
		app.Logger().Warn("saving a Google Drive profile picture", "connection", r.Id, "error", err)
	}
}
func (p *Platform) startGoogleBackupConnection(e *core.RequestEvent) error {
	ns, err := secretNamespace(e, "writers")
	if err != nil {
		return err
	}
	conf, err := googleBackupOAuth(e.App)
	if err != nil {
		return err
	}
	var body struct {
		Name string `json:"name"`
	}
	if e.BindBody(&body) != nil {
		return e.BadRequestError("Invalid connection.", nil)
	}
	name, err := cleanSecretName(body.Name)
	if err != nil {
		return e.BadRequestError(err.Error(), nil)
	}
	state, verifier := randomHex(32), oauth2.GenerateVerifier()
	h := &p.driveAuth
	h.Lock()
	defer h.Unlock()
	if h.states == nil {
		h.states = map[string]driveAuthorization{}
	}
	for key, pending := range h.states {
		if time.Now().After(pending.expires) {
			delete(h.states, key)
		}
	}
	count := 0
	for _, pending := range h.states {
		if pending.user == e.Auth.Id {
			count++
		}
	}
	if count >= 10 {
		return apis.NewApiError(429, "Finish a pending connection or try again later.", nil)
	}
	if len(h.states) >= 1000 {
		return apis.NewApiError(429, "Too many pending connections. Try again later.", nil)
	}
	h.states[state] = driveAuthorization{user: e.Auth.Id, namespace: ns.Id, name: name, verifier: verifier, expires: time.Now().Add(10 * time.Minute)}
	return e.JSON(200, map[string]string{"url": conf.AuthCodeURL(state, oauth2.AccessTypeOffline, oauth2.SetAuthURLParam("prompt", "consent"), oauth2.S256ChallengeOption(verifier))})
}
func (p *Platform) completeGoogleBackupConnection(e *core.RequestEvent) (result error) {
	var body struct {
		Code  string `json:"code"`
		State string `json:"state"`
	}
	if e.BindBody(&body) != nil || body.Code == "" {
		return e.BadRequestError("Google authorization was not completed.", nil)
	}
	h := &p.driveAuth
	h.Lock()
	pending, ok := h.states[body.State]
	if ok && pending.user == e.Auth.Id {
		delete(h.states, body.State)
	}
	h.Unlock()
	if !ok || pending.user != e.Auth.Id || time.Now().After(pending.expires) {
		return e.BadRequestError("This connection request expired. Connect Google Drive again.", nil)
	}
	if err := scheduledNamespaceAccess(e.App, pending.namespace, e.Auth, true); err != nil {
		return err
	}
	event := activityEvent{Namespace: pending.namespace, Action: activityExplicitActions["POST backup-connections/google-drive/complete"], ResourceType: "namespace", ResourceID: pending.namespace}
	activityUser(e, &event)
	// All OAuth and provider network calls finish before reserving the database writer.
	defer func() {
		if result != nil {
			event.Result, event.ErrorCode = "failed", "connection_failed"
			_ = writeActivity(e.App, event)
		}
	}()
	conf, err := googleBackupOAuth(e.App)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(e.Request.Context(), 45*time.Second)
	defer cancel()
	token, err := conf.Exchange(ctx, body.Code, oauth2.VerifierOption(pending.verifier))
	if err != nil || token.RefreshToken == "" {
		return e.BadRequestError("Google Drive authorization failed. Connect again and grant offline access.", nil)
	}
	destination := api.GoogleDriveDestination{ClientID: conf.ClientID, ClientSecret: conf.ClientSecret, RefreshToken: token.RefreshToken}
	drive := googledrive.New(ctx, destination)
	folder, err := drive.CreateFolder(ctx, "angelbase exports")
	if err != nil {
		return e.BadRequestError("The backup folder could not be created in Google Drive. Try connecting again.", nil)
	}
	avatar := ""
	if photo, photoErr := drive.UserPhoto(ctx); photoErr == nil {
		avatar = photo
	} else {
		e.App.Logger().Warn("reading a Google Drive profile picture", "error", photoErr)
	}
	var saved *core.Record
	err = e.App.RunInTransaction(func(tx core.App) error {
		if err := scheduledNamespaceAccess(tx, pending.namespace, e.Auth, true); err != nil {
			return err
		}
		c, err := tx.FindCollectionByNameOrId("backup_connections")
		if err != nil {
			return err
		}
		saved = core.NewRecord(c)
		saved.Set("namespace", pending.namespace)
		saved.Set("created_by", e.Auth.Id)
		saved.Set("name", pending.name)
		saved.Set("provider", "google_drive")
		saved.Set("folder_id", folder)
		saved.Set("avatar_url", avatar)
		saved.Set("token", token.RefreshToken)
		if err = tx.Save(saved); err != nil {
			return err
		}
		event.ResourceType, event.ResourceID, event.ResourceName = "backup_connection", saved.Id, pending.name
		event.Result, event.Details = "succeeded", map[string]any{"provider": "google_drive"}
		return writeActivity(tx, event)
	})
	if err != nil {
		return err
	}
	return e.JSON(200, map[string]any{"namespace": pending.namespace, "connection": backupConnectionView(saved)})
}
func (p *Platform) deleteBackupConnection(e *core.RequestEvent) error {
	ns, err := secretNamespace(e, "writers")
	if err != nil {
		return err
	}
	var event *activityEvent
	err = e.App.RunInTransaction(func(tx core.App) error {
		if err := scheduledNamespaceAccess(tx, ns.Id, e.Auth, true); err != nil {
			return err
		}
		r, err := tx.FindRecordById("backup_connections", e.Request.PathValue("connection"))
		if err != nil || r.GetString("namespace") != ns.Id {
			return e.NotFoundError("Connection not found.", nil)
		}
		event = &activityEvent{Namespace: ns.Id, Action: activityExplicitActions["DELETE namespaces/{id}/backup-connections/{connection}"], ResourceType: "backup_connection", ResourceID: r.Id, ResourceName: r.GetString("name"), Result: "succeeded"}
		activityUser(e, event)
		if err = tx.Delete(r); err != nil {
			return err
		}
		if err = writeActivity(tx, *event); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		if event != nil {
			event.Result, event.ErrorCode = "failed", "disconnect_failed"
			_ = writeActivity(e.App, *event)
		}
		return err
	}
	return e.NoContent(http.StatusNoContent)
}
