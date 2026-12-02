package pbauth

import (
	"net/http"
	"strconv"
	"time"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

func (p *Provider) wait(e *core.RequestEvent, client string) time.Duration {
	if p.config.Limit == nil {
		return 0
	}
	return p.config.Limit(e.RealIP(), client[:min(len(client), 512)])
}

func rateLimited(e *core.RequestEvent, wait time.Duration) error {
	e.Response.Header().Set("Cache-Control", "no-store")
	e.Response.Header().Set("Retry-After", strconv.FormatInt(int64(wait.Round(time.Second)/time.Second)+1, 10))
	return e.JSON(http.StatusTooManyRequests, map[string]string{"error": "temporarily_unavailable"})
}

func cleanupOAuth(app core.App) error {
	now := time.Now().UTC()
	return app.RunInTransaction(func(tx core.App) error {
		if err := cleanupRegisteredClients(tx, now); err != nil {
			return err
		}
		for _, batch := range []struct {
			collection string
			filter     string
			params     dbx.Params
		}{
			{requestCollection, "(code = '' && expires <= {:now}) || (code != '' && redeemed = false && code_expires <= {:now})",
				dbx.Params{"now": now.Format(types.DefaultDateLayout)}},
			{tokenCollection, "expires <= {:now} && (kind = 'access' || spent = false)",
				dbx.Params{"now": now.Format(types.DefaultDateLayout)}},
			{sessionCollection, "revoked = true || created <= {:past} || (last_used_at != '' && last_used_at <= {:idle}) || (last_used_at = '' && created <= {:pending})",
				dbx.Params{"past": now.Add(-refreshMax).Format(types.DefaultDateLayout), "idle": now.Add(-refreshIdle).Format(types.DefaultDateLayout), "pending": now.Add(-requestLifetime - codeLifetime).Format(types.DefaultDateLayout)}},
		} {
			records, err := tx.FindRecordsByFilter(batch.collection, batch.filter, "id", 200, 0, batch.params)
			if err != nil {
				return err
			}
			for _, record := range records {
				if err := tx.Delete(record); err != nil {
					return err
				}
			}
		}
		return nil
	})
}
