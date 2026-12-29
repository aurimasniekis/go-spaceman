package authz

import (
	"fmt"
	"slices"
)

// Role is a built-in role (SM-AUTH-003).
type Role string

// Built-in roles, weakest first.
const (
	RoleViewer   Role = "viewer"
	RoleOperator Role = "operator"
	RoleAdmin    Role = "admin"
)

// Roles lists the built-in roles, weakest first.
var Roles = []Role{RoleViewer, RoleOperator, RoleAdmin}

// Valid reports whether r is a built-in role.
func (r Role) Valid() bool { return slices.Contains(Roles, r) }

func (r Role) atLeast(o Role) bool {
	return slices.Index(Roles, r) >= slices.Index(Roles, o) && r.Valid() && o.Valid()
}

// Permission is one (object, action) pair. GlobalOnly permissions are only ever granted in the "*" domain: a space
// admin cannot manage nodes, users or catalogs.
type Permission struct {
	Object     string
	Action     string
	GlobalOnly bool
}

func (p Permission) valid() bool { return p.Object != "" && p.Action != "" }

// String renders obj:act.
func (p Permission) String() string { return p.Object + ":" + p.Action }

func perm(obj, act string) Permission { return Permission{Object: obj, Action: act} }
func global(obj, act string) Permission {
	return Permission{Object: obj, Action: act, GlobalOnly: true}
}

// The permission catalog. Separate objects exist for terminals, recordings, secrets, queues, human actions and
// approvals, nodes, templates, subscriptions and replay, MCP and skills, KB and global administration (SM-AUTH-004).
var (
	SpaceRead  = perm("space", "read")
	SpaceWrite = perm("space", "write")
	// SpaceCreate and SpaceDelete are global: creating or purging a space is administration across the installation.
	SpaceCreate = global("space", "create")
	SpacePurge  = global("space", "purge")
	SpaceMove   = global("space", "relocate")
	// SpaceExport downloads a space's records and files as a plaintext archive (ADR-0045); only admins hold it.
	SpaceExport = perm("space", "export")

	NodeRead   = global("node", "read")
	NodeWrite  = global("node", "write")
	NodeEnroll = global("node", "enroll")

	RunRead    = perm("run", "read")
	RunControl = perm("run", "control") // launch, stop, interrupt, restart control
	// RunDiag is needed, on top of run:control, to launch a diagnostic run (audited as every launch, SM-CTRL-004).
	RunDiag = perm("run", "diagnose")

	TerminalWatch    = perm("terminal", "watch")
	TerminalTakeover = perm("terminal", "takeover")
	RecordingRead    = perm("recording", "read")
	RecordingDelete  = perm("recording", "delete")

	InboxRead  = perm("inbox", "read")
	InboxWrite = perm("inbox", "write")
	// InboxReadOwn reads only the inbox items the principal filed itself (ADR-0117): items from the operator source with
	// the principal's user and API token. inbox:read gives full access; a scoped token grant can carry this one instead.
	InboxReadOwn = perm("inbox", "read_own")
	QueueRead    = perm("queue", "read")
	// QueueReadOwn reads only the tasks linked from the inbox items the principal filed itself (ADR-0117).
	QueueReadOwn = perm("queue", "read_own")
	QueueWrite   = perm("queue", "write") // reorder, cancel, reassign
	MessageRead  = perm("message", "read")
	MessageWrite = perm("message", "write") // send to agents, acknowledge, reply and resolve operator messages

	HumanRead      = perm("human_action", "read")
	HumanRespond   = perm("human_action", "respond") // answer, complete, acknowledge, comment, assign
	ApprovalDecide = perm("approval", "decide")      // approve or deny permission requests

	ApprovalPolicyRead  = perm("approval_policy", "read")
	ApprovalPolicyWrite = global("approval_policy", "write") // which operations need approval

	AttachmentRead = perm("attachment", "read")
	// AttachmentReadOwn reads only the files handed over (ADR-0132) for the inbox items the principal's API token filed.
	AttachmentReadOwn = perm("attachment", "read_own")
	AttachmentWrite   = perm("attachment", "write")

	SubscriptionRead  = perm("subscription", "read")
	SubscriptionWrite = perm("subscription", "write")
	ReplayExecute     = perm("replay", "execute")

	KBRead      = perm("kb", "read")
	KBWrite     = perm("kb", "write")
	MemoryRead  = perm("memory", "read")
	MemoryWrite = perm("memory", "write")

	SpaceConfigRead  = perm("space_config", "read") // roles, prompts bindings, limits, policies of a space
	SpaceConfigWrite = perm("space_config", "write")
	// RetentionWrite changes a space's retention periods (ADR-0045): a shorter period deletes data in the next daily
	// pass, so it is held by admins only, like recording:delete, on top of space_config:write.
	RetentionWrite = perm("retention", "write")
	// RoleRenameAdmin retries or closes a stuck role rename (ADR-0093 addendum): a close gives up the node's move of the
	// role's memory folder and leaves it orphaned, so only admins hold it, on top of nothing a rename itself needs.
	RoleRenameAdmin = perm("space_role_rename", "admin")
	// TelegramGroupWrite binds a Telegram group to a space or unbinds it (ADR-0083 amendment TG-13): everyone in the
	// group may then read the space's summaries through the bot, so it is held by admins only, on top of
	// space_config:write.
	TelegramGroupWrite = perm("telegram_group", "write")

	// InquiryAsk asks a space a question and cancels one's own (ADR-0130). InquiryReadOwn reads the inquiries the API token
	// asked itself; InquiryRead reads all of the space's, as their askers see them.
	InquiryAsk     = perm("inquiry", "ask")
	InquiryReadOwn = perm("inquiry", "read_own")
	InquiryRead    = perm("inquiry", "read")
	// InquiryConfigure turns a space's inquiries on, changes their settings and confirms their account: only an
	// installation administrator does.
	InquiryConfigure = global("inquiry", "configure")
	// InquiryReview shows held inquiry answers and decides them, and opens the transcript, recording and terminal of an
	// inquiry run (ADR-0130). It is used from a signed-in web session only, whoever else holds it (auth.WebSession).
	InquiryReview = perm("inquiry", "review")

	// Cross-space access (ADR-0038): a space's permissions per peer and its incoming and outgoing requests.
	XSpaceRead  = perm("xspace", "read")
	XSpaceWrite = perm("xspace", "write")

	SecretWrite = perm("secret", "write") // write-only: secrets are never readable through any permission

	TemplateRead  = perm("template", "read")
	TemplateWrite = global("template", "write")
	// HumanTypePermissionWrite changes who may see, create and respond to a human-action type in a space
	// (SM-HUI-008, ADR-0050): authorization, so admins only.
	HumanTypePermissionWrite = perm("human_type_permission", "write")
	HumanTypeRead            = perm("human_type", "read")
	HumanTypeWrite           = global("human_type", "write")
	PromptRead               = perm("prompt", "read")
	PromptWrite              = global("prompt", "write")
	MCPRead                  = perm("mcp", "read")
	MCPWrite                 = global("mcp", "write")
	SkillRead                = perm("skill", "read")
	SkillWrite               = global("skill", "write")
	AccountRead              = global("account", "read")
	AccountWrite             = global("account", "write")
	ConnectionRead           = global("event_connection", "read")
	ConnectionWrite          = global("event_connection", "write")

	UserRead    = global("user", "read")
	UserWrite   = global("user", "write")
	TokenAdmin  = global("token", "admin") // see and revoke other users' tokens
	AuditRead   = global("audit", "read")
	BackupRun   = global("backup", "run")
	SystemRead  = global("system", "read")
	SystemWrite = global("system", "write")
)

// catalog lists every permission of the catalog above, so a permission can be named in a scoped grant (ADR-0117).
// TestCatalogListsEveryPermission keeps it complete.
var catalog = []Permission{
	SpaceRead, SpaceWrite, SpaceCreate, SpacePurge, SpaceMove, SpaceExport, NodeRead, NodeWrite, NodeEnroll, RunRead, RunControl, RunDiag, TerminalWatch, TerminalTakeover, RecordingRead, RecordingDelete, InboxRead, InboxWrite, InboxReadOwn, QueueRead, QueueReadOwn, QueueWrite, MessageRead, MessageWrite, HumanRead, HumanRespond, ApprovalDecide, ApprovalPolicyRead, ApprovalPolicyWrite, AttachmentRead, AttachmentReadOwn, AttachmentWrite, SubscriptionRead, SubscriptionWrite, ReplayExecute, KBRead, KBWrite, MemoryRead, MemoryWrite, SpaceConfigRead, SpaceConfigWrite, RetentionWrite, RoleRenameAdmin, TelegramGroupWrite, InquiryAsk, InquiryReadOwn, InquiryRead, InquiryConfigure, InquiryReview, XSpaceRead, XSpaceWrite, SecretWrite, TemplateRead, TemplateWrite, HumanTypePermissionWrite, HumanTypeRead, HumanTypeWrite, PromptRead, PromptWrite, MCPRead, MCPWrite, SkillRead, SkillWrite, AccountRead, AccountWrite, ConnectionRead, ConnectionWrite, UserRead, UserWrite, TokenAdmin, AuditRead, BackupRun, SystemRead, SystemWrite,
}

// PermissionByName returns the catalog permission named "object:action" (as Permission.String renders it).
func PermissionByName(name string) (Permission, bool) {
	for _, p := range catalog {
		if p.String() == name {
			return p, true
		}
	}
	return Permission{}, false
}

// ScopeError is why a scoped grant's permission list is refused.
type ScopeError struct {
	Name   string
	Reason string
}

func (e *ScopeError) Error() string {
	if e.Name == "" {
		return e.Reason
	}
	return fmt.Sprintf("permission %q %s", e.Name, e.Reason)
}

// MaxScopedPermissions bounds the permission list of one scoped grant.
const MaxScopedPermissions = 32

// ScopePermissions validates the permission list that narrows a grant of role r in domain (ADR-0117) and returns it
// sorted and de-duplicated. It fails closed: the list must name at least one permission, and every name must be a
// catalog permission that r itself holds and that is effective in domain (a global-only permission only in "*").
// Wildcards are not permissions.
func ScopePermissions(r Role, domain string, names []string) ([]string, error) {
	if !r.Valid() {
		return nil, &ScopeError{Reason: "the grant's role is unknown"}
	}
	if len(names) == 0 {
		return nil, &ScopeError{Reason: "a permission list must name at least one permission (omit it for the whole role)"}
	}
	if len(names) > MaxScopedPermissions {
		return nil, &ScopeError{Reason: fmt.Sprintf("a permission list names at most %d permissions", MaxScopedPermissions)}
	}
	out := make([]string, 0, len(names))
	for _, n := range names {
		p, ok := PermissionByName(n)
		switch {
		case !ok:
			return nil, &ScopeError{Name: n, Reason: "is not a known permission"}
		case !RoleHas(r, p):
			return nil, &ScopeError{Name: n, Reason: fmt.Sprintf("is not held by the role %s", r)}
		case p.GlobalOnly && domain != Global:
			return nil, &ScopeError{Name: n, Reason: "is only effective in the domain \"*\""}
		}
		out = append(out, p.String())
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// rolePermissions defines what each role may do; stronger roles include the weaker roles' permissions.
var rolePermissions = map[Role][]Permission{
	RoleViewer: {
		SpaceRead, RunRead, InboxRead, InboxReadOwn, QueueRead, QueueReadOwn, MessageRead, HumanRead, AttachmentRead, AttachmentReadOwn, SubscriptionRead, KBRead,
		MemoryRead, SpaceConfigRead, TemplateRead, HumanTypeRead, PromptRead, MCPRead, SkillRead, NodeRead, ApprovalPolicyRead, XSpaceRead,
		InquiryReadOwn,
	},
	RoleOperator: {
		SpaceWrite, RunControl, RunDiag, TerminalWatch, RecordingRead, InboxWrite, QueueWrite, MessageWrite, HumanRespond, ApprovalDecide,
		AttachmentWrite, SubscriptionWrite, ReplayExecute, KBWrite, MemoryWrite, SpaceConfigWrite, ConnectionRead, XSpaceWrite,
		InquiryAsk, InquiryRead, InquiryReview,
	},
	// Admins hold every permission ("*"), including terminal takeover, recording deletion, secrets and,
	// in the "*" domain, global administration.
}

// policyRows returns the Casbin p rows (role, obj, act).
func policyRows() [][]string {
	rows := [][]string{{string(RoleAdmin), "*", "*"}}
	for i, r := range Roles[:len(Roles)-1] {
		for _, inherited := range Roles[:i+1] {
			for _, p := range rolePermissions[inherited] {
				rows = append(rows, []string{string(r), p.Object, p.Action})
			}
		}
	}
	return rows
}

// Permissions returns the effective permission list of a role (for documentation and the UI).
func Permissions(r Role) []Permission {
	if r == RoleAdmin {
		return []Permission{{Object: "*", Action: "*"}}
	}
	var out []Permission
	for _, inherited := range Roles[:slices.Index(Roles, r)+1] {
		out = append(out, rolePermissions[inherited]...)
	}
	return out
}

// RoleHas reports whether a role holds perm in some domain: admins hold every permission; a GlobalOnly permission is
// still only effective in the "*" domain (see Engine.Allowed).
func RoleHas(r Role, p Permission) bool {
	if r == RoleAdmin {
		return true
	}
	if !r.Valid() {
		return false
	}
	for _, q := range Permissions(r) {
		if q.Object == p.Object && q.Action == p.Action {
			return true
		}
	}
	return false
}
