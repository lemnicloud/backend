package api

import (
	rv "angelcloud/backend/api/runner/v1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"unicode/utf8"
)

type RPCTableColumn struct {
	Label string `json:"label"`
	Type  string `json:"type"`
}
type RPCTableAction struct {
	Label string            `json:"label"`
	Bind  map[string]string `json:"bind,omitempty"`
}
type RPCTable struct {
	Title       string                     `json:"title"`
	RowKey      string                     `json:"row_key"`
	Columns     map[string]*RPCTableColumn `json:"columns"`
	ColumnOrder []string                   `json:"column_order,omitempty"`
	Actions     map[string]*RPCTableAction `json:"actions,omitempty"`
	RowActions  map[string]*RPCTableAction `json:"row_actions,omitempty"`
}
type RPCTableQuery struct {
	Limit  int32  `json:"limit,omitempty"`
	Cursor string `json:"cursor,omitempty"`
	RowKey string `json:"row_key,omitempty"`
}
type RPCInvocationContext struct {
	Table       string `json:"table"`
	Action      string `json:"action"`
	RowKey      string `json:"row_key,omitempty"`
	RowRevision string `json:"row_revision,omitempty"`
}
type RPCTableRow struct {
	ID       string                         `json:"id"`
	Revision string                         `json:"revision"`
	Values   map[string]any                 `json:"values"`
	Actions  map[string]*rv.RPCAvailability `json:"actions,omitempty"`
}
type RPCTableRead struct {
	Protocol   int32          `json:"protocol"`
	Rows       []*RPCTableRow `json:"rows"`
	NextCursor string         `json:"next_cursor,omitempty"`
}

func (q RPCTableQuery) Validate() error {
	if q.Limit < 0 || q.Limit > 100 || len(q.Cursor) > 512 || len(q.RowKey) > 160 || q.RowKey != "" && (q.Cursor != "" || q.Limit != 0) {
		return errors.New("invalid table query")
	}
	return nil
}
func (q RPCTableQuery) PageSize() int {
	if q.RowKey != "" {
		return 1
	}
	if q.Limit == 0 {
		return 50
	}
	return int(q.Limit)
}
func (c *RPCInvocationContext) Hash() string {
	if c == nil {
		return ""
	}
	b, _ := json.Marshal(c)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}
func (c *RPCInvocationContext) Proto() *rv.RPCInvocationContext {
	if c == nil {
		return nil
	}
	return &rv.RPCInvocationContext{Table: c.Table, Action: c.Action, RowKey: c.RowKey, RowRevision: c.RowRevision}
}
func RPCContextFromProto(c *rv.RPCInvocationContext) *RPCInvocationContext {
	if c == nil {
		return nil
	}
	return &RPCInvocationContext{c.Table, c.Action, c.RowKey, c.RowRevision}
}
func (q RPCTableQuery) Proto() *rv.RPCTableQuery {
	return &rv.RPCTableQuery{Limit: q.Limit, Cursor: q.Cursor, RowKey: q.RowKey}
}
func RPCTableQueryFromProto(q *rv.RPCTableQuery) RPCTableQuery {
	if q == nil {
		return RPCTableQuery{}
	}
	return RPCTableQuery{q.Limit, q.Cursor, q.RowKey}
}

func (d *RPCDescriptor) validateTables() error {
	if len(d.Tables) > 16 {
		return errors.New("too many tables")
	}
	keys := []string{}
	referenced := map[string]bool{}
	for key, t := range d.Tables {
		keys = append(keys, key)
		if !RPCKey.MatchString(key) || t == nil || t.Title == "" || len(t.Title) > 160 || t.RowKey != "id" || len(t.Columns) == 0 || len(t.Columns) > 16 || len(t.Actions)+len(t.RowActions) > 32 {
			return errors.New("invalid table")
		}
		columns := []string{}
		for k, c := range t.Columns {
			columns = append(columns, k)
			if !RPCKey.MatchString(k) || c == nil || c.Label == "" || len(c.Label) > 160 || !slices.Contains([]string{"text", "integer", "number", "boolean"}, c.Type) {
				return errors.New("invalid table column")
			}
		}
		if !validOrder(t.ColumnOrder, columns) {
			return errors.New("invalid column order")
		}
		for _, set := range []map[string]*RPCTableAction{t.Actions, t.RowActions} {
			for op, a := range set {
				o := d.Operations[op]
				if o == nil || o.Type == "message" || a == nil || a.Label == "" || len(a.Label) > 160 {
					return errors.New("invalid table action")
				}
				referenced[op] = true
				for field, col := range a.Bind {
					f := o.Fields[field]
					c := t.Columns[col]
					if f == nil || f.IsPassword() || c == nil || f.Type != c.Type {
						return errors.New("invalid table binding")
					}
				}
			}
		}
		for _, a := range t.Actions {
			if len(a.Bind) != 0 {
				return errors.New("header action cannot bind row fields")
			}
		}
	}
	if !validOrder(d.TableOrder, keys) {
		return errors.New("invalid table order")
	}
	for key, o := range d.Operations {
		if o.Hidden && (o.Read || o.PostInstall || !referenced[key]) {
			return errors.New("hidden operation must belong to a table and cannot be post-install")
		}
	}
	return nil
}
func (d *RPCDescriptor) ContextAction(key string, c *RPCInvocationContext) (*RPCTableAction, error) {
	o := d.Operations[key]
	if o == nil {
		return nil, errors.New("unknown operation")
	}
	if c == nil {
		if o.Hidden {
			return nil, errors.New("table context required")
		}
		return nil, nil
	}
	t := d.Tables[c.Table]
	if t == nil || c.Action != key || len(c.RowKey) > 160 || len(c.RowRevision) > 128 {
		return nil, errors.New("invalid table context")
	}
	var a *RPCTableAction
	if c.RowKey == "" {
		if c.RowRevision != "" {
			return nil, errors.New("invalid row context")
		}
		a = t.Actions[key]
	} else {
		if c.RowRevision == "" {
			return nil, errors.New("row revision required")
		}
		a = t.RowActions[key]
	}
	if a == nil {
		return nil, errors.New("undeclared table action")
	}
	return a, nil
}
func (d *RPCDescriptor) ResolveValues(key string, c *RPCInvocationContext, values map[string]any, row *RPCTableRow) (map[string]any, error) {
	a, err := d.ContextAction(key, c)
	if err != nil {
		return nil, err
	}
	merged := map[string]any{}
	for k, v := range values {
		merged[k] = v
	}
	if c != nil && c.RowKey != "" {
		if row == nil || row.ID != c.RowKey || row.Revision != c.RowRevision {
			return nil, errors.New("stale_row")
		}
		if available := row.Actions[key]; available == nil || !available.Available {
			return nil, errors.New("operation_unavailable")
		}
		for field, col := range a.Bind {
			if _, ok := values[field]; ok {
				return nil, errors.New("bound field override")
			}
			merged[field] = row.Values[col]
		}
	}
	if err := d.Operations[key].ValidateValues(merged); err != nil {
		return nil, err
	}
	return merged, nil
}
func (r *RPCTableRead) Validate(t *RPCTable, q RPCTableQuery) error {
	if r == nil || t == nil || r.Protocol != 1 || r.Rows == nil || len(r.Rows) > q.PageSize() || len(r.NextCursor) > 512 || q.RowKey != "" && r.NextCursor != "" {
		return errors.New("invalid table response")
	}
	seen := map[string]bool{}
	for _, row := range r.Rows {
		if row == nil || row.ID == "" || len(row.ID) > 160 || row.Revision == "" || len(row.Revision) > 128 || seen[row.ID] || len(row.Values) != len(t.Columns) || len(row.Actions) > len(t.RowActions) || q.RowKey != "" && row.ID != q.RowKey {
			return errors.New("invalid table row")
		}
		seen[row.ID] = true
		for k, c := range t.Columns {
			v, ok := row.Values[k]
			if !ok {
				return errors.New("missing table cell")
			}
			if s, ok := v.(string); ok && (!utf8.ValidString(s) || len(s) > 4096) {
				return errors.New("invalid table text")
			}
			f := RPCField{Type: c.Type}
			if f.validate(v) != nil {
				return errors.New("invalid table cell")
			}
		}
		for k, a := range row.Actions {
			if t.RowActions[k] == nil || a == nil || len(a.Reason) > 2000 {
				return errors.New("invalid row action")
			}
		}
	}
	return nil
}
func (r *RPCTableRead) Proto() *rv.RPCTableRead {
	p := &rv.RPCTableRead{Protocol: r.Protocol, NextCursor: r.NextCursor}
	for _, r := range r.Rows {
		p.Rows = append(p.Rows, &rv.RPCTableRow{Id: r.ID, Revision: r.Revision, Values: RPCValuesToProto(r.Values), Actions: r.Actions})
	}
	return p
}
func RPCTableReadFromProto(p *rv.RPCTableRead) *RPCTableRead {
	if p == nil {
		return nil
	}
	r := &RPCTableRead{Protocol: p.Protocol, NextCursor: p.NextCursor, Rows: []*RPCTableRow{}}
	for _, v := range p.Rows {
		if v == nil {
			return nil
		}
		r.Rows = append(r.Rows, &RPCTableRow{v.Id, v.Revision, RPCValuesFromProto(v.Values), v.Actions})
	}
	return r
}
func tablesToProto(tables map[string]*RPCTable) map[string]*rv.RPCTable {
	if len(tables) == 0 {
		return nil
	}
	out := map[string]*rv.RPCTable{}
	for k, t := range tables {
		v := &rv.RPCTable{Title: t.Title, RowKey: t.RowKey, ColumnOrder: t.ColumnOrder, Columns: map[string]*rv.RPCTableColumn{}, Actions: map[string]*rv.RPCTableAction{}, RowActions: map[string]*rv.RPCTableAction{}}
		for k, c := range t.Columns {
			v.Columns[k] = &rv.RPCTableColumn{Label: c.Label, Type: c.Type}
		}
		for k, a := range t.Actions {
			v.Actions[k] = &rv.RPCTableAction{Label: a.Label, Bind: a.Bind}
		}
		for k, a := range t.RowActions {
			v.RowActions[k] = &rv.RPCTableAction{Label: a.Label, Bind: a.Bind}
		}
		out[k] = v
	}
	return out
}
func tablesFromProto(tables map[string]*rv.RPCTable) map[string]*RPCTable {
	if len(tables) == 0 {
		return nil
	}
	out := map[string]*RPCTable{}
	for k, t := range tables {
		if t == nil {
			continue
		}
		v := &RPCTable{Title: t.Title, RowKey: t.RowKey, ColumnOrder: t.ColumnOrder, Columns: map[string]*RPCTableColumn{}, Actions: map[string]*RPCTableAction{}, RowActions: map[string]*RPCTableAction{}}
		for k, c := range t.Columns {
			if c != nil {
				v.Columns[k] = &RPCTableColumn{c.Label, c.Type}
			}
		}
		for k, a := range t.Actions {
			if a != nil {
				v.Actions[k] = &RPCTableAction{a.Label, a.Bind}
			}
		}
		for k, a := range t.RowActions {
			if a != nil {
				v.RowActions[k] = &RPCTableAction{a.Label, a.Bind}
			}
		}
		out[k] = v
	}
	return out
}
