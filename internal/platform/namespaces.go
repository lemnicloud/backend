package platform

import (
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"

	"angelcloud/backend/internal/platformkey"
)

type addNamespaceMemberRequest struct {
	Handle string `json:"handle"`
	Role   string `json:"role"`
}

var namespaceRoles = []string{"owner", "admin", "developer", "viewer"}

var roleFields = []string{"readers", "writers", "admins"}

// Set by the backend, never by an API client.
var backendNamespaceFields = []string{"grafana_org_id", "logs_account_id", "credits_hour", "credits_minute", "encryption_key", "allowance_credit"}

func (p *Platform) bindNamespaces() {
	// Personal namespace pictures belong to personal_for, which may be another user
	// when a superadmin is browsing. Expose only the picture URL, not the account.
	p.app.OnRecordEnrich("namespaces").BindFunc(func(e *core.RecordEnrichEvent) error {
		e.Record.WithCustomData(true)
		e.Record.Set("avatar_url", "")
		if e.Record.GetString("kind") == "personal" {
			owner, err := e.App.FindRecordById("users", e.Record.GetString("personal_for"))
			if err != nil {
				return err
			}
			if avatar := owner.GetString("avatar"); avatar != "" {
				e.Record.Set("avatar_url", "/api/files/"+url.PathEscape(owner.Collection().Id)+"/"+url.PathEscape(owner.Id)+"/"+url.PathEscape(avatar))
			}
		}
		return e.Next()
	})

	// Every user gets a personal namespace, created in the same transaction as the user.
	// A single Save isn't transactional on its own, so open one around the whole create.
	p.app.OnRecordCreate("users").BindFunc(func(e *core.RecordEvent) error {
		return e.App.RunInTransaction(func(txApp core.App) error {
			e.App = txApp
			return e.Next()
		})
	})
	p.app.OnRecordCreateExecute("users").BindFunc(func(e *core.RecordEvent) error {
		if err := e.Next(); err != nil {
			return err
		}
		return createPersonalNamespace(e.App, e.Record)
	})

	// A user can't be deleted while their personal namespace still holds services.
	p.app.OnRecordDeleteExecute("users").BindFunc(func(e *core.RecordEvent) error {
		// A shared namespace always keeps an owner, and the memberships go with the user.
		owned, err := e.App.FindAllRecords("namespace_members", dbx.HashExp{"user": e.Record.Id, "role": "owner"})
		if err != nil {
			return err
		}
		for _, m := range owned {
			shared, err := e.App.FindRecordById("namespaces", m.GetString("namespace"))
			if err == nil && shared.GetString("kind") == "shared" && ownerCount(e.App, shared.Id) <= 1 {
				return errors.New("the user is the only owner of the namespace " + shared.GetString("slug") + "; add another owner or delete it first")
			}
		}
		ns, err := e.App.FindFirstRecordByData("namespaces", "personal_for", e.Record.Id)
		if err == nil {
			if n, _ := e.App.CountRecords("services", dbx.HashExp{"namespace": ns.Id}); n > 0 {
				return errors.New("the user's personal namespace still holds services; move or delete them first")
			}
			if err := e.App.Delete(ns); err != nil {
				return err
			}
		}
		return e.Next()
	})

	// approved, namespace_creator and superadmin are operator grants. A user cannot set them on sign-up or later.
	// Confirming the verification email sets approved in its own hook, which does not pass through here.
	keepGrants := func(e *core.RecordRequestEvent) error {
		e.Record.Set("name", strings.TrimSpace(e.Record.GetString("name")))
		if !e.HasSuperuserAuth() {
			for _, field := range []string{"approved", "namespace_creator", "superadmin"} {
				keep := false
				if orig := e.Record.Original(); orig != nil {
					keep = orig.GetBool(field)
				}
				e.Record.Set(field, keep)
			}
		}
		return e.Next()
	}
	p.app.OnRecordCreateRequest("users").BindFunc(keepGrants)
	p.app.OnRecordUpdateRequest("users").BindFunc(keepGrants)

	// Role fields are derived from memberships; never accept them from the API.
	// They start as just the creator, which the owner membership below confirms,
	// so the create response already shows them. Limits are the operators'.
	p.app.OnRecordCreateRequest("namespaces").BindFunc(func(e *core.RecordRequestEvent) error {
		e.Record.Set("personal_for", nil)
		// An operator creates a namespace without becoming a member, then adds its owners.
		if e.HasSuperuserAuth() {
			for _, f := range roleFields {
				e.Record.Set(f, nil)
			}
			for _, f := range backendNamespaceFields {
				e.Record.Set(f, nil)
			}
			return e.Next()
		}
		if !isUser(e.Auth) {
			return e.ForbiddenError("API keys cannot create namespaces.", nil)
		}
		if !userMayCreateNamespaces(e.App, e.Auth) {
			return e.ForbiddenError("Creating namespaces is turned off. Contact your administrator.", nil)
		}
		for _, f := range roleFields {
			e.Record.Set(f, []string{e.Auth.Id})
		}
		for _, f := range namespaceLimitFields {
			e.Record.Set(f, 0)
		}
		e.Record.Set("credits", 0)
		e.Record.Set("monthly_allowance_credit", 0)
		for _, f := range backendNamespaceFields {
			e.Record.Set(f, nil)
		}
		return e.App.RunInTransaction(func(txApp core.App) error {
			e.App = txApp
			if err := e.Next(); err != nil {
				return err
			}
			// The creator owns a new shared namespace.
			return addMember(txApp, e.Record.Id, e.Auth.Id, "owner")
		})
	})
	p.app.OnRecordUpdateRequest("namespaces").BindFunc(func(e *core.RecordRequestEvent) error {
		// A request loaded before a charge may only save the fields it changed.
		e.Record.IgnoreUnchangedFields(true)
		for _, f := range roleFields {
			e.Record.Set(f, e.Record.Original().Get(f))
		}
		for _, f := range backendNamespaceFields {
			e.Record.Set(f, e.Record.Original().Get(f))
		}
		if !e.HasSuperuserAuth() {
			for _, f := range namespaceLimitFields {
				e.Record.Set(f, e.Record.Original().Get(f))
			}
			e.Record.Set("credits", e.Record.Original().Get("credits"))
			e.Record.Set("monthly_allowance_credit", e.Record.Original().Get("monthly_allowance_credit"))
			e.Record.Set("charge_credits", false)
		}
		// Only a shared namespace keeps a picture of its own. Personal and system updates leave avatar as it was.
		if e.Record.GetString("kind") != "shared" {
			e.Record.Set("avatar", e.Record.Original().Get("avatar"))
		}
		return e.Next()
	})
	// logs_account_id is the namespace's VictoriaLogs tenant. Assigned once, on create.
	// credits_minute is the UTC minute, on a five-minute mark, when this namespace is charged.
	p.app.OnRecordCreate("namespaces").BindFunc(func(e *core.RecordEvent) error {
		account, err := nextLogAccount(e.App)
		if err != nil {
			return err
		}
		minute, err := randomCreditMinute()
		if err != nil {
			return err
		}
		e.Record.Set("logs_account_id", account)
		e.Record.Set("credits_minute", minute)
		e.Record.Set("charge_credits", false)
		// The key is bound to the namespace's id, so the id has to be settled first.
		if e.Record.Id == "" {
			e.Record.Set("id", core.GenerateDefaultRandomId())
		}
		wrapped, err := platformkey.NewNamespaceKey(e.App.DataDir(), e.Record.Id)
		if err != nil {
			return err
		}
		e.Record.Set("encryption_key", wrapped)
		return e.Next()
	})
	// A namespace's key never changes: replacing it would lose its data. Only rotation may.
	p.app.OnRecordUpdate("namespaces").BindFunc(func(e *core.RecordEvent) error {
		e.Record.Set("encryption_key", e.Record.Original().Get("encryption_key"))
		return e.Next()
	})
	p.app.OnRecordValidate("namespaces").BindFunc(func(e *core.RecordEvent) error {
		if err := validateNamespaceLimits(e.Record); err != nil {
			return err
		}
		return e.Next()
	})
	// Deleting a shared namespace: its services and volumes go first, each with its own
	// confirmation (a volume's data can't be recovered). Its networks hold nothing and go with
	// it, as its memberships do. A personal namespace goes only with its user.
	p.app.OnRecordDeleteRequest("namespaces").BindFunc(func(e *core.RecordRequestEvent) error {
		ns := e.Record
		if ns.GetString("kind") != "shared" {
			return e.BadRequestError("A personal namespace can't be deleted.", nil)
		}
		if !e.HasSuperuserAuth() && !isNamespaceSuperadmin(e.Auth) && !isRole(e.App, ns.Id, e.Auth.Id, "owner") {
			return e.ForbiddenError("Only an owner can delete a namespace.", nil)
		}
		if msg := namespaceDeleteBlocker(e.App, ns.Id); msg != "" {
			return e.BadRequestError(msg, nil)
		}
		return e.App.RunInTransaction(func(txApp core.App) error {
			networks, err := txApp.FindAllRecords("networks", dbx.HashExp{"namespace": ns.Id})
			if err != nil {
				return err
			}
			for _, n := range networks {
				if err := txApp.Delete(n); err != nil {
					return err
				}
			}
			e.App = txApp
			return e.Next()
		})
	})

	// Owner changes need an owner, and a namespace always keeps at least one owner.
	p.app.OnRecordCreateRequest("namespace_members").BindFunc(func(e *core.RecordRequestEvent) error {
		if e.Record.GetString("role") == "owner" && !e.HasSuperuserAuth() && !isNamespaceSuperadmin(e.Auth) && !isRole(e.App, e.Record.GetString("namespace"), e.Auth.Id, "owner") {
			return e.ForbiddenError("Only an owner can add an owner.", nil)
		}
		return e.Next()
	})
	p.app.OnRecordUpdateRequest("namespace_members").BindFunc(func(e *core.RecordRequestEvent) error {
		orig := e.Record.Original()
		if orig.GetString("namespace") != e.Record.GetString("namespace") || orig.GetString("user") != e.Record.GetString("user") {
			return e.BadRequestError("A membership's namespace and user can't change.", nil)
		}
		wasOwner, isOwner := orig.GetString("role") == "owner", e.Record.GetString("role") == "owner"
		if wasOwner != isOwner {
			if !e.HasSuperuserAuth() && !isNamespaceSuperadmin(e.Auth) && !isRole(e.App, e.Record.GetString("namespace"), e.Auth.Id, "owner") {
				return e.ForbiddenError("Only an owner can grant or revoke ownership.", nil)
			}
			if wasOwner && ownerCount(e.App, e.Record.GetString("namespace")) <= 1 {
				return e.BadRequestError("A namespace must keep at least one owner.", nil)
			}
		}
		return e.Next()
	})
	p.app.OnRecordDeleteRequest("namespace_members").BindFunc(func(e *core.RecordRequestEvent) error {
		if e.Record.GetString("role") == "owner" {
			if !e.HasSuperuserAuth() && !isNamespaceSuperadmin(e.Auth) && !isRole(e.App, e.Record.GetString("namespace"), e.Auth.Id, "owner") {
				return e.ForbiddenError("Only an owner can remove an owner.", nil)
			}
			if ownerCount(e.App, e.Record.GetString("namespace")) <= 1 {
				return e.BadRequestError("A namespace must keep at least one owner.", nil)
			}
		}
		return e.Next()
	})

	// Keep readers/writers/admins in sync with memberships, in the same transaction.
	sync := func(e *core.RecordEvent) error {
		if err := e.Next(); err != nil {
			return err
		}
		return syncRoles(e.App, e.Record.GetString("namespace"))
	}
	p.app.OnRecordCreateExecute("namespace_members").BindFunc(sync)
	p.app.OnRecordUpdateExecute("namespace_members").BindFunc(sync)
	p.app.OnRecordDeleteExecute("namespace_members").BindFunc(func(e *core.RecordEvent) error {
		namespace, user := e.Record.GetString("namespace"), e.Record.GetString("user")
		if err := e.Next(); err != nil {
			return err
		}
		if err := syncRoles(e.App, namespace); err != nil {
			return err
		}
		connections, err := e.App.FindAllRecords("github_connections", dbx.HashExp{"namespace": namespace, "user": user})
		if err != nil {
			return err
		}
		for _, connection := range connections {
			connection.Set("revoked_at", types.NowDateTime())
			connection.Set("access_token", "")
			connection.Set("refresh_token", "")
			if err := e.App.Save(connection); err != nil {
				return err
			}
		}
		return nil
	})
}

type namespaceMemberView struct {
	AvatarURL string `json:"avatar_url"`
	ID        string `json:"id"`
	Role      string `json:"role"`
	Name      string `json:"name"`
	Handle    string `json:"handle"`
}

// listNamespaceMembers returns the name and handle of each member to anyone who can read the
// namespace. The users collection stays private, so a membership expand cannot load another account.
func (p *Platform) listNamespaceMembers(e *core.RequestEvent) error {
	ns, err := e.App.FindRecordById("namespaces", e.Request.PathValue("id"))
	if err != nil || !canAccess(e.App, e.Auth, ns, "readers") {
		return e.NotFoundError("Namespace not found.", nil)
	}
	members, err := e.App.FindAllRecords("namespace_members", dbx.HashExp{"namespace": ns.Id})
	if err != nil {
		return err
	}
	out := make([]namespaceMemberView, 0, len(members))
	for _, m := range members {
		view := namespaceMemberView{ID: m.Id, Role: m.GetString("role")}
		if user, err := e.App.FindRecordById("users", m.GetString("user")); err == nil {
			view.Name = user.GetString("name")
			view.Handle = user.GetString("handle")
			if avatar := user.GetString("avatar"); avatar != "" {
				view.AvatarURL = "/api/files/" + url.PathEscape(user.Collection().Id) + "/" + url.PathEscape(user.Id) + "/" + url.PathEscape(avatar)
			}
		}
		out = append(out, view)
	}
	slices.SortStableFunc(out, func(a, b namespaceMemberView) int {
		if ra, rb := slices.Index(namespaceRoles, a.Role), slices.Index(namespaceRoles, b.Role); ra != rb {
			return ra - rb
		}
		return strings.Compare(a.Handle, b.Handle)
	})
	return e.JSON(http.StatusOK, out)
}

// addNamespaceMember lets the console add an existing account by its public handle without
// making the users collection searchable. Membership updates and deletes continue through the
// records API, where the collection rules and request hooks enforce the same role boundaries.
func (p *Platform) addNamespaceMember(e *core.RequestEvent) error {
	ns, err := e.App.FindRecordById("namespaces", e.Request.PathValue("id"))
	if err != nil || !canAccess(e.App, e.Auth, ns, "readers") {
		return e.NotFoundError("Namespace not found.", nil)
	}
	if ns.GetString("kind") != "shared" {
		return e.BadRequestError("Members can only be added to a shared namespace.", nil)
	}
	isOwner := isNamespaceSuperadmin(e.Auth) || isRole(e.App, ns.Id, e.Auth.Id, "owner")
	// A key with Write can manage members as an admin can, but never ownership.
	if !isOwner && !isRole(e.App, ns.Id, e.Auth.Id, "admin") && !(isAPIKey(e.Auth) && canAccess(e.App, e.Auth, ns, "admins")) {
		return e.ForbiddenError("Only an owner or admin can manage members.", nil)
	}

	var req addNamespaceMemberRequest
	if err := e.BindBody(&req); err != nil {
		return e.BadRequestError("Invalid body.", err)
	}
	req.Handle = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(req.Handle)), "@")
	if req.Handle == "" || !slices.Contains(namespaceRoles, req.Role) {
		return e.BadRequestError("A handle and valid role are required.", nil)
	}
	if req.Role == "owner" && !isOwner {
		return e.ForbiddenError("Only an owner can add an owner.", nil)
	}
	user, err := e.App.FindFirstRecordByData("users", "handle", req.Handle)
	if err != nil {
		return e.NotFoundError("No account has that handle.", nil)
	}
	if _, err := e.App.FindFirstRecordByFilter("namespace_members",
		"namespace = {:ns} && user = {:user}", dbx.Params{"ns": ns.Id, "user": user.Id}); err == nil {
		return e.BadRequestError("That account is already a member.", nil)
	}

	var member *core.Record
	err = e.App.RunInTransaction(func(tx core.App) error {
		if err := addMember(tx, ns.Id, user.Id, req.Role); err != nil {
			return err
		}
		created, err := tx.FindFirstRecordByFilter("namespace_members",
			"namespace = {:ns} && user = {:user}", dbx.Params{"ns": ns.Id, "user": user.Id})
		member = created
		return err
	})
	if err != nil {
		return err
	}
	return e.JSON(http.StatusCreated, member)
}

// nextLogAccount takes the next VictoriaLogs AccountID. One statement, so two creates
// can't get the same number. 0 is never handed out.
func nextLogAccount(app core.App) (int, error) {
	var account int
	err := app.DB().NewQuery(`UPDATE log_account SET next = next + 1 WHERE id = 1 RETURNING next - 1`).Row(&account)
	return account, err
}

func createPersonalNamespace(app core.App, user *core.Record) error {
	col, err := app.FindCollectionByNameOrId("namespaces")
	if err != nil {
		return err
	}
	ns := core.NewRecord(col)
	ns.Set("slug", user.GetString("handle"))
	ns.Set("kind", "personal")
	ns.Set("personal_for", user.Id)
	if err := app.Save(ns); err != nil {
		return err
	}
	return addMember(app, ns.Id, user.Id, "owner")
}

func addMember(app core.App, namespaceID, userID, role string) error {
	col, err := app.FindCollectionByNameOrId("namespace_members")
	if err != nil {
		return err
	}
	m := core.NewRecord(col)
	m.Set("namespace", namespaceID)
	m.Set("user", userID)
	m.Set("role", role)
	return app.Save(m)
}

// syncRoles recomputes a namespace's role fields from its memberships.
func syncRoles(app core.App, namespaceID string) error {
	ns, err := app.FindRecordById("namespaces", namespaceID)
	if err != nil {
		return nil // the namespace itself is being deleted
	}
	members, err := app.FindAllRecords("namespace_members", dbx.HashExp{"namespace": namespaceID})
	if err != nil {
		return err
	}
	var readers, writers, admins []string
	for _, m := range members {
		user, role := m.GetString("user"), m.GetString("role")
		readers = append(readers, user)
		switch role {
		case "owner", "admin":
			admins = append(admins, user)
			writers = append(writers, user)
		case "developer":
			writers = append(writers, user)
		}
	}
	ns.Set("readers", readers)
	ns.Set("writers", writers)
	ns.Set("admins", admins)
	return app.Save(ns.IgnoreUnchangedFields(true))
}

func isRole(app core.App, namespaceID, userID, role string) bool {
	m, err := app.FindFirstRecordByFilter("namespace_members",
		"namespace = {:ns} && user = {:user}", dbx.Params{"ns": namespaceID, "user": userID})
	return err == nil && m.GetString("role") == role
}

func ownerCount(app core.App, namespaceID string) int64 {
	n, _ := app.CountRecords("namespace_members", dbx.HashExp{"namespace": namespaceID, "role": "owner"})
	return n
}

// namespaceDeleteBlocker says what still has to go before a namespace can be deleted, or "".
func namespaceDeleteBlocker(app core.App, namespaceID string) string {
	if n, _ := app.CountRecords("services", dbx.HashExp{"namespace": namespaceID}); n > 0 {
		return "Delete this namespace's services first."
	}
	volumes, err := app.FindAllRecords("volumes", dbx.HashExp{"namespace": namespaceID})
	if err != nil {
		return "This namespace couldn't be checked. Try again."
	}
	for _, v := range volumes {
		if v.GetString("desired_state") != "deleted" {
			return "Delete this namespace's volumes first."
		}
	}
	if len(volumes) > 0 {
		return "This namespace's volumes are still being deleted. Try again in a minute."
	}
	return ""
}
