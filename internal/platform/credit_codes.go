package platform

import (
	"database/sql"
	"errors"
	"net/http"
	"regexp"
	"strings"

	"ganigeorgiev.com/pocketbase/dbx"
	validation "ganigeorgiev.com/pocketbase/ozzo-validation/v4"
	"ganigeorgiev.com/pocketbase/pocketbase/apis"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

var creditCodePattern = regexp.MustCompile(`^[A-Z0-9-]{4,32}$`)

func (p *Platform) bindCreditCodes() {
	// pending_code is a gift card typed at sign-up. A user can set it only then.
	p.app.OnRecordUpdateRequest("users").BindFunc(func(e *core.RecordRequestEvent) error {
		if !e.HasSuperuserAuth() {
			e.Record.Set("pending_code", e.Record.Original().GetString("pending_code"))
		}
		return e.Next()
	})
	p.app.OnRecordValidate("users").BindFunc(func(e *core.RecordEvent) error {
		pending := normalizeCreditCode(e.Record.GetString("pending_code"))
		if pending != "" && !creditCodePattern.MatchString(pending) {
			return validation.Errors{"pending_code": validation.NewError("validation_invalid_code", "Use 4 to 32 letters, digits, or dashes.")}
		}
		e.Record.Set("pending_code", pending)
		return e.Next()
	})

	// An empty uses-allowed becomes 1, so a new card is single-use until an operator raises it.
	p.app.OnRecordValidate("credit_codes").BindFunc(func(e *core.RecordEvent) error {
		code := normalizeCreditCode(e.Record.GetString("code"))
		if !creditCodePattern.MatchString(code) {
			return validation.Errors{"code": validation.NewError("validation_invalid_code", "Use 4 to 32 letters, digits, or dashes.")}
		}
		e.Record.Set("code", code)
		if e.Record.GetFloat("max_uses") < 1 {
			e.Record.Set("max_uses", 1)
		}
		return e.Next()
	})
}

func (p *Platform) redeemCreditCodeRequest(e *core.RequestEvent) error {
	var body struct {
		Code string `json:"code"`
	}
	if err := e.BindBody(&body); err != nil {
		return e.BadRequestError("Enter a code.", err)
	}
	result, err := redeemCreditCode(e.App, e.Auth, body.Code)
	if err != nil {
		return err
	}
	return e.JSON(http.StatusOK, result)
}

type creditRedeemResult struct {
	Credits float64 `json:"credits"`
}

// redeemCreditCode adds a gift card to the user's personal namespace.
func redeemCreditCode(app core.App, user *core.Record, raw string) (creditRedeemResult, error) {
	code := normalizeCreditCode(raw)
	if code == "" {
		return creditRedeemResult{}, apis.NewBadRequestError("Enter a code.", nil)
	}
	if !creditCodePattern.MatchString(code) {
		return creditRedeemResult{}, apis.NewBadRequestError("Use 4 to 32 letters, digits, or dashes.", nil)
	}
	var result creditRedeemResult
	err := app.RunInTransaction(func(tx core.App) error {
		gift, err := tx.FindFirstRecordByData("credit_codes", "code", code)
		if errors.Is(err, sql.ErrNoRows) {
			return apis.NewBadRequestError("Unknown code.", nil)
		}
		if err != nil {
			return err
		}
		result, err = redeemGift(tx, user, gift)
		return err
	})
	return result, err
}

func redeemGift(tx core.App, user, gift *core.Record) (creditRedeemResult, error) {
	if _, err := tx.FindFirstRecordByFilter("credit_redemptions", "user = {:u} && code = {:c}", dbx.Params{"u": user.Id, "c": gift.GetString("code")}); err == nil {
		return creditRedeemResult{}, apis.NewBadRequestError("You already used this code.", nil)
	} else if !errors.Is(err, sql.ErrNoRows) {
		return creditRedeemResult{}, err
	}
	res, err := tx.DB().NewQuery(`UPDATE credit_codes SET uses = uses + 1 WHERE id = {:id} AND active = 1 AND uses < max_uses`).Bind(dbx.Params{"id": gift.Id}).Execute()
	if err != nil {
		return creditRedeemResult{}, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return creditRedeemResult{}, err
	}
	if n == 0 {
		fresh, err := tx.FindRecordById("credit_codes", gift.Id)
		if err != nil {
			return creditRedeemResult{}, err
		}
		if !fresh.GetBool("active") {
			return creditRedeemResult{}, apis.NewBadRequestError("This code is not active.", nil)
		}
		return creditRedeemResult{}, apis.NewBadRequestError("This code has been used up.", nil)
	}
	amount := gift.GetFloat("credits")
	if err := addPersonalCredits(tx, user.Id, amount); err != nil {
		return creditRedeemResult{}, err
	}
	if err := writeRedemption(tx, user.Id, gift.GetString("code"), amount); err != nil {
		return creditRedeemResult{}, alreadyUsed(err, "You already used this code.")
	}
	return creditRedeemResult{Credits: amount}, nil
}

func addPersonalCredits(app core.App, userID string, amount float64) error {
	ns, err := app.FindFirstRecordByData("namespaces", "personal_for", userID)
	if err != nil {
		return err
	}
	ns.Set("credits", ns.GetFloat("credits")+amount)
	return app.Save(ns)
}

func writeRedemption(app core.App, userID, code string, credits float64) error {
	col, err := app.FindCollectionByNameOrId("credit_redemptions")
	if err != nil {
		return err
	}
	rec := core.NewRecord(col)
	rec.Set("user", userID)
	rec.Set("code", code)
	rec.Set("credits", credits)
	return app.Save(rec)
}

func normalizeCreditCode(s string) string {
	return strings.ReplaceAll(strings.ToUpper(strings.TrimSpace(s)), " ", "")
}

func alreadyUsed(err error, message string) error {
	if err != nil && strings.Contains(err.Error(), "UNIQUE") {
		return apis.NewBadRequestError(message, nil)
	}
	return err
}
