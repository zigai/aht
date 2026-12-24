package history

const (
	RoleUser       Role = "user"
	RoleAssistant  Role = "assistant"
	RoleAgent      Role = "agent"
	RoleContext    Role = "context"
	RoleTool       Role = "tool"
	RoleToolCall   Role = "tool-call"
	RoleToolOutput Role = "tool-output"
	RoleAll        Role = "all"
)

const (
	StatusSearched    Status = "searched"
	StatusSkipped     Status = "skipped"
	StatusMissing     Status = "missing"
	StatusUnsupported Status = "unsupported"
	StatusFailed      Status = "failed"
)

// Role is the author of a message part. An excerpt's Role is user, assistant,
// context, tool-call, tool-output, or tool when a harness stores a call and its
// output together. A query also accepts agent, an alias of assistant, and all;
// an empty query Role selects user and assistant parts. A RoleTool query
// selects every tool part.
type Role string

// Status is a source's coverage in a [Result].
type Status string

// Valid reports whether r is an explicit role accepted in a [Query].
func (r Role) Valid() bool {
	switch r {
	case RoleUser, RoleAssistant, RoleAgent, RoleContext, RoleTool, RoleToolCall, RoleToolOutput,
		RoleAll:
		return true
	}

	return false
}

func toolRole(r Role) bool {
	return r == RoleTool || r == RoleToolCall || r == RoleToolOutput
}
