package platform

import (
	"time"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/mails"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/routine"
)

// Only approved users change anything. Anyone else can sign in and look around (their personal
// namespace exists from sign-up). Confirming the verification email sets approved. An operator
// can set it false later to disable the account. Password reset and email change also set
// verified. On an account that is not approved yet, that is cleared so the link can still
// grant access. Leave OTP and OAuth2 off. They can set verified without granting access.

// userWritableCollections are the collections users write through the records API. Releases,
// environment variables and the rest are written by the backend, behind deploy and putEnv.
var userWritableCollections = []string{"namespaces", "namespace_members", "services", "networks", "volumes", "pages"}

func accessDeniedMessage(auth *core.Record) string {
	if auth != nil && auth.Verified() {
		return "This account is disabled. An administrator has to turn access back on before you can create or change anything."
	}
	return "Verify your email before creating or changing anything. Check your inbox for the link, or send it again from the console."
}

func (p *Platform) bindApproved() {
	check := func(e *core.RecordRequestEvent) error {
		if !approvedOrNotUser(e.Auth) {
			return e.ForbiddenError(accessDeniedMessage(e.Auth), nil)
		}
		return e.Next()
	}
	p.app.OnRecordCreateRequest(userWritableCollections...).BindFunc(check)
	p.app.OnRecordUpdateRequest(userWritableCollections...).BindFunc(check)
	p.app.OnRecordDeleteRequest(userWritableCollections...).BindFunc(check)

	// The first confirmation grants access. A code typed at sign-up is applied then.
	// A bad code does not stop confirmation. A later confirmation must not undo an operator setting approved false.
	p.app.OnRecordConfirmVerificationRequest("users").BindFunc(func(e *core.RecordConfirmVerificationRequestEvent) error {
		pending := ""
		if !e.Record.Verified() {
			e.Record.Set("approved", true)
			pending = normalizeCreditCode(e.Record.GetString("pending_code"))
			e.Record.Set("pending_code", "")
		}
		if err := e.Next(); err != nil {
			return err
		}
		if pending != "" {
			if _, err := redeemCreditCode(e.App, e.Record, pending); err != nil {
				e.App.Logger().Warn("signup credit code", "user", e.Record.Id, "error", err)
			}
		}
		return nil
	})

	// Those flows set verified without being the verification link. Clear that on an account
	// that is not approved yet, so the link can still grant access. Leave a verified account
	// alone, or a disabled user could confirm again and turn access back on.
	undo := func(already bool, app core.App, record *core.Record, resend bool) error {
		if already {
			return nil
		}
		return dropVerificationUntilApproved(app, record, resend)
	}
	p.app.OnRecordConfirmPasswordResetRequest("users").BindFunc(func(e *core.RecordConfirmPasswordResetRequestEvent) error {
		already := e.Record.Verified()
		if err := e.Next(); err != nil {
			return err
		}
		return undo(already, e.App, e.Record, false)
	})
	p.app.OnRecordConfirmEmailChangeRequest("users").BindFunc(func(e *core.RecordConfirmEmailChangeRequestEvent) error {
		already := e.Record.Verified()
		if err := e.Next(); err != nil {
			return err
		}
		// The old link names the previous address, so send a new one.
		return undo(already, e.App, e.Record, true)
	})

	p.app.OnRecordCreateRequest("users").BindFunc(func(e *core.RecordRequestEvent) error {
		if err := e.Next(); err != nil {
			return err
		}
		sendVerificationEmail(e.App, e.Record)
		return nil
	})
}

// approvedOrNotUser is false only for a signed-in user who isn't approved. Superusers and
// requests without a user (refused by the collections' rules anyway) pass.
func approvedOrNotUser(auth *core.Record) bool {
	return auth == nil || !auth.Collection().IsAuth() || auth.Collection().Name != "users" || auth.GetBool("approved")
}

// requireApproved wraps a route handler for users so an unapproved one is refused.
func requireApproved(next func(*core.RequestEvent) error) func(*core.RequestEvent) error {
	return func(e *core.RequestEvent) error {
		if !approvedOrNotUser(e.Auth) {
			return e.ForbiddenError(accessDeniedMessage(e.Auth), nil)
		}
		return next(e)
	}
}

// dropVerificationUntilApproved undoes a verified flag that a flow other than the
// verification link just set. An approved account keeps it.
func dropVerificationUntilApproved(app core.App, record *core.Record, resend bool) error {
	if record == nil || record.GetBool("approved") || !record.Verified() {
		return nil
	}
	record.SetVerified(false)
	if err := app.Save(record); err != nil {
		return err
	}
	if resend {
		sendVerificationEmail(app, record)
	}
	return nil
}

// sendVerificationEmail mails the confirmation link. A failure is logged and signup still succeeds.
// The resend key matches PocketBase's request-verification limit, so the console cannot send another within 2 minutes.
func sendVerificationEmail(app core.App, record *core.Record) {
	if record == nil || record.Collection().Name != "users" || record.Verified() || record.Email() == "" {
		return
	}
	routine.FireAndForget(func() {
		if err := mails.SendRecordVerification(app, record); err != nil {
			app.Logger().Error("Failed to send verification email", "error", err, "user", record.Id)
			return
		}
		key := "@limitVerificationEmail_" + record.Collection().Id + record.Id
		app.Store().Set(key, struct{}{})
		time.AfterFunc(2*time.Minute, func() { app.Store().Remove(key) })
	})
}
