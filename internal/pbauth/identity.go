package pbauth

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"angelcloud/backend/internal/platformkey"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

const identityResource = "userinfo"

var identityScopes = []string{"openid", "profile", "email"}

func (p *Provider) identityEnabled(app core.App) bool {
	return p.config.Claims != nil && (p.config.IdentityEnabled == nil || p.config.IdentityEnabled(app))
}

func (p *Provider) IdentityMetadata(e *core.RequestEvent) error {
	if !p.identityEnabled(e.App) {
		return e.NotFoundError("OpenID Connect is unavailable.", nil)
	}
	return e.JSON(http.StatusOK, map[string]any{
		"issuer": p.config.Issuer, "authorization_endpoint": p.config.Issuer + "/oauth/authorize",
		"token_endpoint": p.config.Issuer + "/oauth/token", "userinfo_endpoint": p.config.Issuer + "/oauth/userinfo",
		"jwks_uri": p.config.Issuer + "/oauth/jwks.json", "revocation_endpoint": p.config.Issuer + "/oauth/revoke",
		"response_types_supported": []string{"code"}, "grant_types_supported": []string{"authorization_code", "refresh_token"},
		"subject_types_supported": []string{"public"}, "id_token_signing_alg_values_supported": []string{"RS256"},
		"code_challenge_methods_supported":               []string{"S256"},
		"scopes_supported":                               slices.Concat(identityScopes, p.config.Scopes),
		"token_endpoint_auth_methods_supported":          []string{"none", "client_secret_basic", "client_secret_post"},
		"claims_supported":                               []string{"sub", "iss", "aud", "exp", "iat", "auth_time", "nonce", "at_hash", "name", "preferred_username", "picture", "email", "email_verified"},
		"authorization_response_iss_parameter_supported": true,
	})
}

func (p *Provider) bindLoginProof(app core.App) {
	app.OnRecordAuthRequest(p.config.Users).BindFunc(func(e *core.RecordAuthRequestEvent) error {
		if e.AuthMethod != "password" || e.Token == "" || !p.identityEnabled(e.App) {
			return e.Next()
		}
		key, err := digestKey(e.App)
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		stamp := strconv.FormatInt(now.UnixMilli(), 10)
		proof := stamp + "." + key.digest("login", stamp+"."+e.Token)
		http.SetCookie(e.Response, &http.Cookie{Name: "angelbase_oauth_login", Value: proof, Path: "/api/oauth/consent/",
			HttpOnly: true, Secure: strings.HasPrefix(p.config.Issuer, "https://"), SameSite: http.SameSiteLaxMode})
		return e.Next()
	})
}

func loginTime(e *core.RequestEvent, key digester) time.Time {
	cookie, err := e.Request.Cookie("angelbase_oauth_login")
	if err != nil {
		return time.Time{}
	}
	stamp, proof, ok := strings.Cut(cookie.Value, ".")
	if !ok {
		return time.Time{}
	}
	token := strings.TrimPrefix(e.Request.Header.Get("Authorization"), "Bearer ")
	if token == "" || !equalSecret(proof, key.digest("login", stamp+"."+token)) {
		return time.Time{}
	}
	value, err := strconv.ParseInt(stamp, 10, 64)
	if err != nil {
		return time.Time{}
	}
	return time.UnixMilli(value).UTC()
}

func loginRequired(record *core.Record, authenticated time.Time) bool {
	if authenticated.IsZero() {
		return true
	}
	if slices.Contains(strings.Fields(record.GetString("prompt")), "login") &&
		authenticated.Before(record.GetDateTime("expires").Time().Add(-requestLifetime)) {
		return true
	}
	if raw := record.GetString("max_age"); raw != "" {
		seconds, _ := strconv.ParseInt(raw, 10, 32)
		if seconds == 0 {
			return authenticated.Before(record.GetDateTime("expires").Time().Add(-requestLifetime))
		}
		return time.Since(authenticated) > time.Duration(seconds)*time.Second
	}
	return false
}

func identityRemembered(app core.App, user, client *core.Record, scopes []string) (bool, error) {
	if client.GetBool("first_party") {
		return true, nil
	}
	connection, err := activeConnection(app, user.Id, client.Id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if connection.GetBool("revoked") {
		return false, nil
	}
	approved, err := readList(connection, "scopes")
	return slices.Equal(scopes, intersect(scopes, approved)), err
}

func issuerSigningKey(app core.App) (*core.Record, error) {
	record, err := app.FindFirstRecordByData("oauth_signing_keys", "active", true)
	if !errors.Is(err, sql.ErrNoRows) {
		return record, err
	}
	err = app.RunInTransaction(func(tx core.App) error {
		var err error
		record, err = tx.FindFirstRecordByData("oauth_signing_keys", "active", true)
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		record, err = newRecord(tx, "oauth_signing_keys")
		if err != nil {
			return err
		}
		private, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			return err
		}
		kid := randomValue()
		aead, err := platformkey.AEAD(tx.DataDir(), "angelcloud/oauth-signing/v1")
		if err != nil {
			return err
		}
		sealed, err := platformkey.Seal(aead, x509.MarshalPKCS1PrivateKey(private), []byte(kid))
		if err != nil {
			return err
		}
		record.Set("kid", kid)
		record.Set("sealed", sealed)
		record.Set("active", true)
		return tx.Save(record)
	})
	return record, err
}

func privateSigningKey(app core.App, record *core.Record) (*rsa.PrivateKey, error) {
	aead, err := platformkey.AEAD(app.DataDir(), "angelcloud/oauth-signing/v1")
	if err != nil {
		return nil, err
	}
	clear, err := platformkey.Open(aead, record.GetString("sealed"), []byte(record.GetString("kid")))
	if err != nil {
		return nil, err
	}
	return x509.ParsePKCS1PrivateKey(clear)
}

func (p *Provider) JWKS(e *core.RequestEvent) error {
	if !p.identityEnabled(e.App) {
		return e.NotFoundError("OpenID Connect is unavailable.", nil)
	}
	if _, err := issuerSigningKey(e.App); err != nil {
		return oauthError(e, err)
	}
	keys, err := e.App.FindAllRecords("oauth_signing_keys")
	if err != nil {
		return oauthError(e, err)
	}
	out := make([]map[string]string, 0, len(keys))
	for _, key := range keys {
		private, err := privateSigningKey(e.App, key)
		if err != nil {
			return oauthError(e, err)
		}
		out = append(out, map[string]string{"kty": "RSA", "use": "sig", "alg": "RS256", "kid": key.GetString("kid"),
			"n": base64.RawURLEncoding.EncodeToString(private.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(private.E)).Bytes())})
	}
	return e.JSON(http.StatusOK, map[string]any{"keys": out})
}

func subject(app core.App, userID string) (string, error) {
	record, err := app.FindFirstRecordByData("oauth_subjects", "user", userID)
	if errors.Is(err, sql.ErrNoRows) {
		record, err = newRecord(app, "oauth_subjects")
		if err != nil {
			return "", err
		}
		record.Set("user", userID)
		record.Set("subject", randomValue())
		err = app.Save(record)
	}
	if err != nil {
		return "", err
	}
	return record.GetString("subject"), nil
}

func (p *Provider) idToken(app core.App, client, request, connection *core.Record, accessToken string, now time.Time) (string, error) {
	sub, err := subject(app, connection.GetString("user"))
	if err != nil {
		return "", err
	}
	key, err := issuerSigningKey(app)
	if err != nil {
		return "", err
	}
	private, err := privateSigningKey(app, key)
	if err != nil {
		return "", err
	}
	header, err := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT", "kid": key.GetString("kid")})
	if err != nil {
		return "", err
	}
	atHash := sha256.Sum256([]byte(accessToken))
	claims := map[string]any{"sub": sub, "iss": p.config.Issuer, "aud": client.GetString("client_id"),
		"exp": now.Add(5 * time.Minute).Unix(), "iat": now.Unix(), "auth_time": request.GetDateTime("auth_time").Time().Unix(),
		"at_hash": base64.RawURLEncoding.EncodeToString(atHash[:16])}
	if nonce := request.GetString("nonce"); nonce != "" {
		claims["nonce"] = nonce
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	message := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(payload)
	digest := sha256.Sum256([]byte(message))
	signature, err := rsa.SignPKCS1v15(rand.Reader, private, crypto.SHA256, digest[:])
	if err != nil {
		return "", err
	}
	return message + "." + base64.RawURLEncoding.EncodeToString(signature), nil
}

func (p *Provider) UserInfo(e *core.RequestEvent) error {
	if !p.identityEnabled(e.App) {
		return e.NotFoundError("OpenID Connect is unavailable.", nil)
	}
	e.Response.Header().Set("Cache-Control", "no-store")
	bearer, _ := strings.CutPrefix(e.Request.Header.Get("Authorization"), "Bearer ")
	if e.Request.Method == http.MethodPost && e.Request.Header.Get("Content-Type") != "" {
		form, err := tokenForm(e.Request)
		if err != nil || (form.Has("access_token") && bearer != "") {
			return oauthError(e, invalidRequest)
		}
		if form.Has("access_token") {
			bearer = form.Get("access_token")
		}
	}
	access, err := p.Access(e.App, bearer, identityResource)
	if err != nil {
		e.Response.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
		return e.JSON(http.StatusUnauthorized, map[string]string{"error": "invalid_token"})
	}
	user, err := e.App.FindRecordById(p.config.Users, access.UserID)
	if err != nil {
		return oauthError(e, err)
	}
	claims := map[string]any{}
	if p.config.Claims != nil {
		claims = p.config.Claims(user, access.Scopes)
	}
	claims["sub"], err = subject(e.App, access.UserID)
	if err != nil {
		return oauthError(e, err)
	}
	return e.JSON(http.StatusOK, claims)
}
