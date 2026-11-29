package history

import (
	"encoding/json"
	"slices"
	"strings"
)

var filterRules = []filterRule{
	{
		accepts: Filter.acceptsDirs,
		sql:     func(f Filter) (string, []any) { return directorySQL(f.Dirs) },
	},
	{
		accepts: func(f Filter, c Conversation) bool { return f.acceptsTimes(c) },
		sql: func(f Filter) (string, []any) {
			predicate := "1"

			var args []any

			if !f.Since.IsZero() {
				predicate += " AND c.active>=?"

				args = append(args, f.Since.Unix())
			}

			if !f.Until.IsZero() {
				predicate += " AND c.started<=?"

				args = append(args, f.Until.Unix())
			}

			return predicate, args
		},
	},
	{
		accepts: func(f Filter, c Conversation) bool { return c.Messages >= f.MinMessages },
		sql: func(f Filter) (string, []any) {
			if f.MinMessages > 0 {
				return "c.messages>=?", []any{f.MinMessages}
			}

			return "1", nil
		},
	},
	{
		accepts: func(f Filter, c Conversation) bool { return f.GitBranch == "" || c.GitBranch == f.GitBranch },
		sql: func(f Filter) (string, []any) {
			if f.GitBranch != "" {
				return "c.branch=?", []any{f.GitBranch}
			}

			return "1", nil
		},
	},
	{accepts: func(f Filter, c Conversation) bool {
		return f.Model == "" || strings.Contains(strings.ToLower(c.Model), strings.ToLower(f.Model))
	}, sql: nil},
	{
		accepts: func(f Filter, c Conversation) bool {
			return !slices.Contains(f.ExcludeSessionIDs, c.SessionID)
		},
		sql: func(f Filter) (string, []any) {
			if len(f.ExcludeSessionIDs) == 0 {
				return "1", nil
			}

			ids, err := json.Marshal(f.ExcludeSessionIDs)
			if err != nil {
				panic(err)
			}

			return "c.session NOT IN (SELECT value FROM json_each(?))",
				[]any{
					string(ids),
				}
		},
	},
	{
		accepts: func(f Filter, c Conversation) bool {
			return !f.ExcludeSubagents || c.ParentSessionID == ""
		},
		sql: func(f Filter) (string, []any) {
			if f.ExcludeSubagents {
				return "c.parent_session=''", nil
			}

			return "1", nil
		},
	},
}

var roleRules = []roleRule{
	{role: RoleUser, visible: true, indexed: true},
	{role: RoleAssistant, visible: true, indexed: true},
	{role: RoleContext, visible: false, indexed: true},
	{role: RoleTool, visible: true, indexed: false},
	{role: RoleToolCall, visible: true, indexed: true},
	{role: RoleToolOutput, visible: true, indexed: false},
}

type filterRule struct {
	accepts func(Filter, Conversation) bool
	sql     func(Filter) (string, []any)
}

type roleRule struct {
	role    Role
	visible bool
	indexed bool
}

func (f Filter) accepts(c Conversation) bool {
	for _, rule := range filterRules {
		if !rule.accepts(f, c) {
			return false
		}
	}

	return true
}

func (f Filter) selectionSQL() (string, []any) {
	var predicate strings.Builder
	predicate.WriteString("1")

	var args []any

	for _, rule := range filterRules {
		if rule.sql == nil {
			continue
		}

		fragment, values := rule.sql(f)
		if fragment != "1" {
			predicate.WriteString(" AND (" + fragment + ")")

			args = append(args, values...)
		}
	}

	return predicate.String(), args
}

func (q Query) scansTools() bool {
	return q.IncludeTools || q.IncludeToolCalls
}

// scansToolOutput reports whether the query reads tool output, which only
// native histories hold.
func (q Query) scansToolOutput() bool {
	return q.IncludeTools || q.Role == RoleTool || q.Role == RoleToolOutput
}

func (q Query) acceptsRole(role Role) bool {
	if !q.includesTools(role) {
		return false
	}

	switch q.Role {
	case "":
	case RoleAll:
		return true
	case RoleTool:
		return toolRole(role)
	case RoleUser, RoleAssistant, RoleAgent, RoleContext, RoleToolCall, RoleToolOutput:
		return q.Role == role
	}

	for _, rule := range roleRules {
		if rule.role == role {
			return rule.visible
		}
	}

	return true
}

func (q Query) includesTools(role Role) bool {
	switch role {
	case RoleToolCall:
		return q.scansTools()
	case RoleTool, RoleToolOutput:
		return q.IncludeTools
	case RoleUser, RoleAssistant, RoleAgent, RoleContext, RoleAll:
	}

	return true
}

func indexedRole(role Role) bool {
	for _, rule := range roleRules {
		if role == rule.role {
			return rule.indexed
		}
	}

	return true
}

func (q Query) rolePredicate(filter string, args []any) (string, []any) {
	if q.Role != "" && q.Role != RoleAll && !toolRole(q.Role) {
		return "(" + filter + ") AND p.role=?", append(args, string(q.Role))
	}

	for _, rule := range roleRules {
		if !q.acceptsRole(rule.role) {
			filter = "(" + filter + ") AND p.role<>?"

			args = append(args, string(rule.role))
		}
	}

	return filter, args
}
