// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/capture"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/storeerr"
	"slices"
	"strings"
	"time"
)

// The sentinels of agent session starts and the session API.
var (
	// ErrAgentParentRequired: a portal session starting an agent session named
	// no parent token (run_as_token_id). 400.
	ErrAgentParentRequired = errors.New("portal.run_as_token_required")
	// ErrAgentAccessNone: the parent token cannot start the template: it is not
	// the caller's, not active, lacks gateway:use, or its agent_access does not
	// cover the template. 403.
	ErrAgentAccessNone = errors.New("agents.access_none")
	// ErrAgentRepoNotAllowed: the start names a repository the template does
	// not let the user choose (not editable, or a host outside repo_hosts). 400.
	ErrAgentRepoNotAllowed = errors.New("agents.repo_not_allowed")
	// ErrAgentModelNotAllowed: the start names a model the parent token does
	// not reach (not in AgentModels), e.g. from a stale portal form. 400.
	ErrAgentModelNotAllowed = errors.New("agents.model_not_allowed")
	// ErrAgentSessionNotFound: no session the caller may see has this id. 404.
	ErrAgentSessionNotFound = errors.New("agents.session_not_found")
)

// Instance environment names the gateway owns (Global Constraints).
const (
	EnvGatewayURL       = "OP_GATEWAY_URL"
	EnvRunToken         = "OP_RUN_TOKEN"
	EnvGitURL           = "OP_GIT_URL"
	EnvGitRef           = "OP_GIT_REF"
	EnvSessionID        = "OP_SESSION_ID"
	EnvInitialAgentMode = "INITIAL_AGENT_MODE"
	// EnvCatalogAllowHTTP is "1" when the template lets the container fetch
	// the model catalog over plain http (catalog_allow_http); unset otherwise.
	EnvCatalogAllowHTTP = "OP_CATALOG_ALLOW_HTTP"
	// EnvWorkspaceDir is where the instance sees its live-synced areas
	// (AgentWorkspaceDir), set only when it gets areas.
	EnvWorkspaceDir = "OP_WORKSPACE_DIR"
	// EnvCodexConfig is codex-acp's JSON config merged into the Codex session config.
	EnvCodexConfig = "CODEX_CONFIG"
)

// agentMCPToolTimeoutSeconds is the tool timeout of the gateway MCP server in Codex. Its
// default is 60 s, far below a gateway approval wait (up to approval_wait_seconds, at most
// 3500), so the agent would give up before the gateway answers.
const agentMCPToolTimeoutSeconds = 3600

// AgentRepoInput is a repository named at start.
type AgentRepoInput struct {
	URL string `json:"url"`
	Ref string `json:"ref"`
}

// AgentStartInput is what a portal chat's first run or a task names. A nil
// Repo takes the template's; a nil VaultEntryIDs takes the parent token's
// selection.
type AgentStartInput struct {
	TemplateID    string
	Repo          *AgentRepoInput
	ParentTokenID string
	VaultEntryIDs *[]string
	// Model is the model to start the agent with; empty takes the template's.
	Model string
}

// AgentStartPlan is a checked start: everything the hub needs to start it.
type AgentStartPlan struct {
	Template      routing.AgentTemplate
	UserID        string
	ParentTokenID string
	RepoURL       string
	RepoRef       string
	VaultEntryIDs []string
	Model         string
}

// PrepareAgentStart checks a session start for principal (spec §3, Start 1):
// the module, the template (usable by the caller's user, else
// ErrAgentNotFound), the parent token (a portal session must name one of its
// own tokens, ErrAgentParentRequired when it names none; a bearer is its own
// parent), the parent's agent access (ErrAgentAccessNone), the repository and
// the vault selection, the model (a non-empty one must be in AgentModels of
// the parent, else ErrAgentModelNotAllowed), and that agent sessions can be
// sealed at all (ErrAgentKeyRequired). It reads everything live and writes nothing.
func (s *Service) PrepareAgentStart(ctx context.Context, principal auth.Token, in AgentStartInput) (AgentStartPlan, error) {
	if err := s.RequireAgentsModule(ctx); err != nil {
		return AgentStartPlan{}, err
	}
	if principal.IsService() || principal.UserID == "" {
		return AgentStartPlan{}, ErrAgentServiceNotSupported
	}
	parentID, err := agentStartParentID(principal, in.ParentTokenID)
	if err != nil {
		return AgentStartPlan{}, err
	}
	// The template must be usable by the caller's user; the parent's
	// narrowing is checked separately so its refusal is a 403.
	user := principal
	user.ID = ""
	tpl, ok, err := s.usableTemplate(ctx, user, in.TemplateID)
	if err != nil {
		return AgentStartPlan{}, err
	}
	if !ok {
		return AgentStartPlan{}, ErrAgentNotFound
	}
	parent, err := s.requireParentCoversTemplate(ctx, parentID, principal.UserID, tpl.ID)
	if err != nil {
		return AgentStartPlan{}, err
	}
	if err := s.requireAgentModel(ctx, parent, in.Model); err != nil {
		return AgentStartPlan{}, err
	}
	plan := AgentStartPlan{Model: in.Model, Template: tpl, UserID: principal.UserID, ParentTokenID: parentID, RepoURL: tpl.RepoURL, RepoRef: tpl.RepoRef}
	if err := agentStartRepo(&plan, tpl, in.Repo); err != nil {
		return AgentStartPlan{}, err
	}
	if plan.VaultEntryIDs, err = s.agentStartVaultEntries(ctx, principal.UserID, parentID, in.VaultEntryIDs); err != nil {
		return AgentStartPlan{}, err
	}
	if err := s.requireAgentSealing(); err != nil {
		return AgentStartPlan{}, err
	}
	return plan, nil
}

// agentStartParentID is the parent token a start runs under: a bearer is its
// own parent (naming another is ErrAgentAccessNone), a portal session must
// name one (ErrAgentParentRequired when it names none).
func agentStartParentID(principal auth.Token, named string) (string, error) {
	parentID := strings.TrimSpace(named)
	if principal.ID != "" {
		// A bearer starts sessions as itself.
		if parentID != "" && parentID != principal.ID {
			return "", ErrAgentAccessNone
		}
		parentID = principal.ID
	}
	if parentID == "" {
		return "", ErrAgentParentRequired
	}
	return parentID, nil
}

// requireParentCoversTemplate checks that the parent token exists, is live and
// owned by userID, and may start the template; any refusal is
// ErrAgentAccessNone.
func (s *Service) requireParentCoversTemplate(ctx context.Context, parentID, userID, templateID string) (auth.Token, error) {
	record, err := s.tokens.TokenByID(ctx, parentID)
	if errors.Is(err, storeerr.ErrNotFound) {
		return auth.Token{}, ErrAgentAccessNone
	}
	if err != nil {
		return auth.Token{}, err
	}
	parent, ok := s.liveParentToken(ctx, record, userID)
	if !ok {
		return auth.Token{}, ErrAgentAccessNone
	}
	_, covers, err := s.usableTemplate(ctx, parent, templateID)
	if err != nil {
		return auth.Token{}, err
	}
	if !covers {
		return auth.Token{}, ErrAgentAccessNone
	}
	return parent, nil
}

// agentStartVaultEntries is the start's vault selection: the one named at
// start, else the parent token's. Every entry must be usable by userID and
// their names unambiguous.
func (s *Service) agentStartVaultEntries(ctx context.Context, userID, parentID string, named *[]string) ([]string, error) {
	var ids []string
	if named != nil {
		ids = slices.Clone(*named)
	} else {
		var err error
		if ids, err = s.routes.TokenVaultEntries(ctx, parentID); err != nil {
			return nil, err
		}
	}
	if err := s.requireUsableVaultEntries(ctx, userID, ids); err != nil {
		return nil, err
	}
	if err := s.requireUnambiguousVaultNames(ctx, ids); err != nil {
		return nil, err
	}
	return ids, nil
}

// requireAgentSealing checks that agent session secrets can be sealed at all:
// without a key it is ErrAgentKeyRequired.
func (s *Service) requireAgentSealing() error {
	_, err := capture.SealSecret(s.cipher, s.settingsVolatile, "probe")
	if errors.Is(err, capture.ErrKeyRequired) {
		return ErrAgentKeyRequired
	}
	return err
}

// usableTemplate looks templateID up among the templates principal may start.
// Its callers have read the module switch already (raw, so a failed read is
// an error there): it does not check it again, since the cached second read
// would turn a failed read into an empty list, a definite "not usable".
func (s *Service) usableTemplate(ctx context.Context, principal auth.Token, templateID string) (routing.AgentTemplate, bool, error) {
	if templateID == "" {
		return routing.AgentTemplate{}, false, nil
	}
	usable, _, err := s.usableAgentTemplatesModuleOn(ctx, principal)
	if err != nil {
		return routing.AgentTemplate{}, false, err
	}
	for _, t := range usable {
		if t.ID == templateID {
			return t, true, nil
		}
	}
	return routing.AgentTemplate{}, false, nil
}

// agentStartRepo applies a repository named at start: another URL or ref than
// the template's needs repo_user_editable, and another URL a host the template
// allows (its repo's host or repo_hosts).
func agentStartRepo(plan *AgentStartPlan, tpl routing.AgentTemplate, in *AgentRepoInput) error {
	if in == nil {
		return nil
	}
	repoURL, ref := strings.TrimSpace(in.URL), strings.TrimSpace(in.Ref)
	if repoURL == "" {
		repoURL = tpl.RepoURL
	}
	if ref == "" && repoURL == tpl.RepoURL {
		ref = tpl.RepoRef
	}
	if repoURL == tpl.RepoURL && ref == tpl.RepoRef {
		return nil
	}
	if !tpl.RepoUserEditable {
		return ErrAgentRepoNotAllowed
	}
	if err := validateAgentRepoURL(repoURL); err != nil {
		return err
	}
	if !validAgentRef(ref) {
		return ErrAgentFieldInvalid
	}
	if repoURL != tpl.RepoURL {
		u, err := url.Parse(repoURL)
		if err != nil || !templateAllowsRepoHost(tpl, u.Hostname()) {
			return ErrAgentRepoNotAllowed
		}
	}
	plan.RepoURL, plan.RepoRef = repoURL, ref
	return nil
}

// AgentParentUsable reports whether the session's parent token is still
// usable: it exists, is an active unexpired user token of the session's user
// with gateway:use, and its agent_access still covers the template. Only such
// definite answers are false; a read that failed is an error (the hub then
// skips the decision instead of ending the session parent_locked). While the
// agents module is definitely off the answer is ErrAgentsModuleDisabled: that
// end is module_disabled, not parent_locked. A settings read that failed is a
// plain error, which only skips this check (the raw read, not the fail-closed
// AgentsEnabled).
func (s *Service) AgentParentUsable(ctx context.Context, sess routing.AgentSession) (bool, error) {
	enabled, err := s.readAgentsModule(ctx)
	if err != nil {
		return false, err
	}
	if !enabled {
		return false, ErrAgentsModuleDisabled
	}
	record, err := s.tokens.TokenByID(ctx, sess.ParentTokenID)
	if errors.Is(err, storeerr.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	parent, ok := s.liveParentToken(ctx, record, sess.UserID)
	if !ok {
		return false, nil
	}
	_, covers, err := s.usableTemplate(ctx, parent, sess.TemplateID)
	if err != nil {
		return false, err
	}
	return covers, nil
}

// AgentSessionMCP reports whether the session's parent token has MCP access
// (the gateway MCP server is offered to the agent only then).
func (s *Service) AgentSessionMCP(ctx context.Context, sess routing.AgentSession) bool {
	record, err := s.tokens.TokenByID(ctx, sess.ParentTokenID)
	if err != nil {
		return false
	}
	return s.authTokenFromRecord(ctx, record).EffectiveMcpAccess() != auth.McpAccessNone
}

// AgentInstanceEnv is the instance environment of a session (spec §3, Start
// 3): the released vault entries under their release_env names (each release
// logged), then the gateway-owned values, which win: OP_GATEWAY_URL,
// OP_RUN_TOKEN, OP_SESSION_ID, OP_GIT_URL (the git broker URL of the session's
// repository) and OP_GIT_REF when the session has a repository,
// OP_WORKSPACE_DIR=/workspace when the instance gets areas (see
// AgentSessionAreas) and, with a repository and a writable owner all root,
// OP_REPO_DIR, OP_WORKTREE_DIR and OP_BRANCH (agentRepoEnv), INITIAL_AGENT_MODE, OP_CATALOG_ALLOW_HTTP=1 (only when the template sets catalog_allow_http), and CODEX_CONFIG (only when the parent token has MCP access): the
// gateway MCP server with its tool timeout, merged into a CODEX_CONFIG object a released
// entry set (mergeGatewayMCPConfig). publicBase is the gateway URL agents reach it by (the
// gateway hands the origin of its public URL, without the portal path). The values travel to
// the router only; nothing here is logged or stored.
func (s *Service) AgentInstanceEnv(ctx context.Context, sess routing.AgentSession, runToken, publicBase string, areas []InstanceAreaDTO) (map[string]string, error) {
	env, err := s.ReleaseEnv(ctx, sess)
	if err != nil {
		return nil, err
	}
	tpl, err := s.routes.AgentTemplateByID(ctx, sess.TemplateID)
	if err != nil {
		return nil, err
	}
	base := strings.TrimRight(publicBase, "/")
	env[EnvGatewayURL] = base
	env[EnvRunToken] = runToken
	env[EnvSessionID] = sess.ID
	if sess.RepoURL != "" {
		u, err := url.Parse(sess.RepoURL)
		if err != nil || u.Hostname() == "" {
			return nil, ErrAgentRepoURLInvalid
		}
		env[EnvGitURL] = base + "/git/" + u.Hostname() + "/" + strings.TrimPrefix(u.EscapedPath(), "/")
		env[EnvGitRef] = sess.RepoRef
	}
	if len(areas) > 0 {
		env[EnvWorkspaceDir] = AgentWorkspaceDir
		for k, v := range agentRepoEnv(sess.EffectiveWorktreeKey(), sess.RepoURL, areas) {
			env[k] = v
		}
	}
	mode := tpl.InitialMode
	if mode == "" {
		mode = defaultAgentInitialMode
	}
	env[EnvInitialAgentMode] = mode
	if tpl.CatalogAllowHTTP {
		env[EnvCatalogAllowHTTP] = "1"
	} else {
		delete(env, EnvCatalogAllowHTTP)
	}
	if s.AgentSessionMCP(ctx, sess) {
		env[EnvCodexConfig] = mergeGatewayMCPConfig(env[EnvCodexConfig], base+"/mcp")
	}
	return env, nil
}

// Variables that place the session's repository inside the owner's area (agentRepoEnv).
const (
	EnvRepoDir     = "OP_REPO_DIR"
	EnvWorktreeDir = "OP_WORKTREE_DIR"
	EnvBranch      = "OP_BRANCH"
)

// agentRepoEnv places the session's repository in the shared area: one clone under
// /workspace<owner all root>/repos/<name> (owner all root: /project/<name> for a
// project chat, /me otherwise) and one worktree and branch per worktree key (the
// session id of a fresh session, inherited by a resumed one). It answers nil (the
// old clone path) unless the session has a repository and the owner all root is
// among the areas and writable for the session. A project chat is recognized by its
// /project/<name>/chat root.
func agentRepoEnv(worktreeKey, repoURL string, areas []InstanceAreaDTO) map[string]string {
	if repoURL == "" || worktreeKey == "" {
		return nil
	}
	ownerRoot := "/me"
	for _, a := range areas {
		if strings.HasPrefix(a.Root, "/project/") && strings.HasSuffix(a.Root, "/chat") && strings.Count(a.Root, "/") == 3 {
			ownerRoot = strings.TrimSuffix(a.Root, "/chat")
			break
		}
	}
	writable := false
	for _, a := range areas {
		if a.Root == ownerRoot && a.Access == "rw" {
			writable = true
		}
	}
	if !writable {
		return nil
	}
	repoDir := AgentWorkspaceDir + ownerRoot + "/repos/" + repoDirName(repoURL)
	return map[string]string{
		EnvRepoDir:     repoDir,
		EnvWorktreeDir: repoDir + "/.worktrees/" + worktreeKey,
		EnvBranch:      "op/" + worktreeKey,
	}
}

// repoDirName is the directory name of a repository URL: its last path segment without
// credentials, query and ".git", as one safe path segment. It is never empty, "." or "..".
func repoDirName(repoURL string) string {
	path := repoURL
	if u, err := url.Parse(repoURL); err == nil {
		path = u.Path
	} else {
		path, _, _ = strings.Cut(path, "?")
		path, _, _ = strings.Cut(path, "#")
	}
	path = strings.TrimRight(path, "/")
	if i := strings.LastIndex(path, "/"); i >= 0 {
		path = path[i+1:]
	}
	path = strings.TrimSuffix(path, ".git")
	if t := strings.Trim(path, "."); t == "" {
		return "repo"
	}
	return safeGroupPathName(path)
}

// mergeGatewayMCPConfig puts the gateway MCP server into a CODEX_CONFIG document: its URL,
// the run token from OP_RUN_TOKEN as bearer, and tool_timeout_sec raised to
// agentMCPToolTimeoutSeconds. Everything else in existing (a JSON object a released vault
// entry may have set) is kept; an existing value that is not a JSON object is replaced.
//
// The server is defined whole, not as the timeout alone: codex-acp skips an ACP session/new
// MCP server whose name the CODEX_CONFIG already defines (so a partial entry would drop the
// server and leave a url-less one), and the config entry of the same name wins.
func mergeGatewayMCPConfig(existing, mcpURL string) string {
	doc := map[string]any{}
	if existing != "" {
		var parsed map[string]any
		if json.Unmarshal([]byte(existing), &parsed) == nil && parsed != nil {
			doc = parsed
		}
	}
	for key := range doc {
		// codex-acp folds dotted keys into the tables; ours must not be mixed with them.
		if key == "mcp_servers.gateway" || strings.HasPrefix(key, "mcp_servers.gateway.") {
			delete(doc, key)
		}
	}
	servers, _ := doc["mcp_servers"].(map[string]any)
	if servers == nil {
		servers = map[string]any{}
	}
	servers["gateway"] = map[string]any{
		"url":                  mcpURL,
		"bearer_token_env_var": EnvRunToken,
		"tool_timeout_sec":     agentMCPToolTimeoutSeconds,
	}
	doc["mcp_servers"] = servers
	out, _ := json.Marshal(doc)
	return string(out)
}

// AgentRunTokenTTL is how long a session's run token is valid: the template's
// max_session_seconds plus five minutes (spec §5).
func AgentRunTokenTTL(tpl routing.AgentTemplate) time.Duration {
	secs := tpl.MaxSessionSeconds
	if secs <= 0 {
		secs = defaultAgentMaxSessionSeconds
	}
	return time.Duration(secs)*time.Second + 5*time.Minute
}

// ---- the session API ----

// AgentSessionDTO is a session as the session API shows it. ChatID and
// StopReason are the owner's; a manager's view of another user's session is
// metadata only. Usage is the owner's per-session summary: set on the item
// endpoint and the per-token list, null in the plain lists and in a manager's
// metadata view.
type AgentSessionDTO struct {
	ID              string             `json:"id"`
	ChatID          string             `json:"chat_id,omitempty"`
	UserID          string             `json:"user_id"`
	TemplateID      string             `json:"template_id"`
	TemplateSlug    string             `json:"template_slug,omitempty"`
	TemplateName    string             `json:"template_name,omitempty"`
	ParentTokenID   string             `json:"parent_token_id"`
	ParentTokenName string             `json:"parent_token_name,omitempty"`
	Origin          string             `json:"origin"`
	RepoURL         string             `json:"repo_url,omitempty"`
	RepoRef         string             `json:"repo_ref,omitempty"`
	State           string             `json:"state"`
	EndReason       string             `json:"end_reason,omitempty"`
	ResumedFrom     string             `json:"resumed_from,omitempty"`
	ResumeMode      string             `json:"resume_mode,omitempty"`
	StopReason      string             `json:"stop_reason,omitempty"`
	CreatedAt       time.Time          `json:"created_at"`
	StartedAt       *time.Time         `json:"started_at,omitempty"`
	EndedAt         *time.Time         `json:"ended_at,omitempty"`
	LastActivityAt  time.Time          `json:"last_activity_at"`
	Usage           *AgentSessionUsage `json:"usage"`
}

// agentSessionNames caches template and token names while a list is built.
type agentSessionNames struct {
	s         *Service
	templates map[string]routing.AgentTemplate
	tokens    map[string]string
}

func (n *agentSessionNames) dto(ctx context.Context, sess routing.AgentSession, owner bool) AgentSessionDTO {
	tpl, ok := n.templates[sess.TemplateID]
	if !ok {
		tpl, _ = n.s.routes.AgentTemplateByID(ctx, sess.TemplateID)
		n.templates[sess.TemplateID] = tpl
	}
	name, ok := n.tokens[sess.ParentTokenID]
	if !ok {
		if rec, err := n.s.tokens.TokenByID(ctx, sess.ParentTokenID); err == nil {
			name = rec.Name
		}
		n.tokens[sess.ParentTokenID] = name
	}
	d := AgentSessionDTO{
		ID: sess.ID, UserID: sess.UserID, TemplateID: sess.TemplateID, TemplateSlug: tpl.Slug, TemplateName: tpl.Name,
		ParentTokenID: sess.ParentTokenID, ParentTokenName: name, Origin: sess.Origin, RepoURL: sess.RepoURL, RepoRef: sess.RepoRef,
		State: sess.State, EndReason: sess.EndReason, ResumedFrom: sess.ResumedFrom, ResumeMode: sess.ResumeMode, CreatedAt: sess.CreatedAt, StartedAt: sess.StartedAt, EndedAt: sess.EndedAt,
		LastActivityAt: sess.LastActivityAt,
	}
	if owner {
		d.ChatID = sess.ChatID
	}
	return d
}

func (s *Service) newAgentSessionNames() *agentSessionNames {
	return &agentSessionNames{s: s, templates: map[string]routing.AgentTemplate{}, tokens: map[string]string{}}
}

// ListAgentSessions lists the caller's own sessions, newest first. With all,
// it lists instead the sessions of every template the caller manages (system
// scope: every template, personal ones included) as metadata only: no chat id.
func (s *Service) ListAgentSessions(ctx context.Context, principal auth.Token, all bool) ([]AgentSessionDTO, error) {
	if err := s.RequireAgentsModule(ctx); err != nil {
		return nil, err
	}
	names := s.newAgentSessionNames()
	out := []AgentSessionDTO{}
	if !all {
		if principal.UserID == "" {
			return out, nil
		}
		rows, err := s.routes.AgentSessionsByUser(ctx, principal.UserID)
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			out = append(out, names.dto(ctx, r, true))
		}
		return out, nil
	}
	managed, err := s.sessionListTemplateIDs(ctx, principal)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(managed))
	for id := range managed {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	rows, err := s.routes.AgentSessionsByTemplates(ctx, ids, 0)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		out = append(out, names.dto(ctx, r, false))
	}
	return out, nil
}

// GetAgentSession is one session: the owner sees it whole (with the last
// turn's stop reason from the chat), a manager of its template or a system
// admin sees its metadata; anything else is ErrAgentSessionNotFound.
func (s *Service) GetAgentSession(ctx context.Context, principal auth.Token, id string) (AgentSessionDTO, error) {
	if err := s.RequireAgentsModule(ctx); err != nil {
		return AgentSessionDTO{}, err
	}
	sess, owner, err := s.authorizeAgentSession(ctx, principal, id)
	if err != nil {
		return AgentSessionDTO{}, err
	}
	d := s.newAgentSessionNames().dto(ctx, sess, owner)
	if owner {
		d.StopReason = s.agentChatStopReason(ctx, sess.ChatID)
		usages, err := s.agentSessionUsages(ctx, principal, []routing.AgentSession{sess}, "")
		if err != nil {
			return AgentSessionDTO{}, err
		}
		u := usages[sess.ID]
		d.Usage = &u
	}
	return d, nil
}

// AuthorizeAgentSessionStop returns the session when principal may stop it:
// its owner, a manager of its template, or a system admin (a force stop). A
// plain API bearer (no admin scope) sees all of its user's sessions, like
// chats, but stops only the ones it is the parent of: any other session needs
// a management principal (principalMayManageTokenSetting), the rule of the
// vault writes, so one inference token cannot end its sibling's sessions.
func (s *Service) AuthorizeAgentSessionStop(ctx context.Context, principal auth.Token, id string) (routing.AgentSession, error) {
	if err := s.RequireAgentsModule(ctx); err != nil {
		return routing.AgentSession{}, err
	}
	sess, _, err := s.authorizeAgentSession(ctx, principal, id)
	if err != nil {
		return routing.AgentSession{}, err
	}
	if !principalMayManageTokenSetting(principal) && sess.ParentTokenID != principal.ID {
		return routing.AgentSession{}, ErrPrincipalForbidden
	}
	return sess, nil
}

// authorizeAgentSession loads a session its owner or a manager of its
// template asks for; owner reports which.
func (s *Service) authorizeAgentSession(ctx context.Context, principal auth.Token, id string) (routing.AgentSession, bool, error) {
	sess, err := s.routes.AgentSessionByID(ctx, id)
	if errors.Is(err, storeerr.ErrNotFound) {
		return routing.AgentSession{}, false, ErrAgentSessionNotFound
	}
	if err != nil {
		return routing.AgentSession{}, false, err
	}
	if principal.UserID != "" && sess.UserID == principal.UserID {
		return sess, true, nil
	}
	if isSystem(principal) {
		// Admins see every session (personal templates included), as metadata.
		return sess, false, nil
	}
	if _, _, err := s.authorizeAgentTemplate(ctx, principal, sess.TemplateID); err != nil {
		if errors.Is(err, ErrAgentNotFound) {
			return routing.AgentSession{}, false, ErrAgentSessionNotFound
		}
		return routing.AgentSession{}, false, err
	}
	return sess, false, nil
}

// sessionListTemplateIDs are the templates whose sessions ?all=1 lists: every
// template for a system admin (spec §11 "admins: all, metadata only",
// personal templates included), else the templates principal manages.
func (s *Service) sessionListTemplateIDs(ctx context.Context, principal auth.Token) (map[string]bool, error) {
	if !isSystem(principal) {
		return s.managedAgentTemplateIDs(ctx, principal)
	}
	templates, err := s.routes.AgentTemplates(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(templates))
	for _, t := range templates {
		out[t.ID] = true
	}
	return out, nil
}

// managedAgentTemplateIDs is the set of templates principal manages (see
// authorizeAgentTemplate).
func (s *Service) managedAgentTemplateIDs(ctx context.Context, principal auth.Token) (map[string]bool, error) {
	templates, err := s.routes.AgentTemplates(ctx)
	if err != nil {
		return nil, err
	}
	servers, err := s.managedWorkloadServerSet(ctx, principal)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, t := range templates {
		manages, err := s.managesAgentTemplate(ctx, principal, t, servers)
		if err != nil {
			return nil, err
		}
		if manages {
			out[t.ID] = true
		}
	}
	return out, nil
}

// managedWorkloadServerSet maps each server principal manages to whether it
// has the workload role. A system principal needs none (it manages every
// shared template), so its set is empty.
func (s *Service) managedWorkloadServerSet(ctx context.Context, principal auth.Token) (map[string]bool, error) {
	servers := map[string]bool{}
	if isSystem(principal) {
		return servers, nil
	}
	managed, err := s.workloadManagedServers(ctx, principal)
	if err != nil {
		return nil, err
	}
	for _, srv := range managed {
		servers[srv.ID] = srv.HasRole(routing.ServerRoleWorkload)
	}
	return servers, nil
}

// managesAgentTemplate reports whether principal manages t: a personal
// template only its owner, a shared one a system principal or a manager of
// the workload server its container runs on (servers, from
// managedWorkloadServerSet). A template whose container is gone is managed by
// no one but the system.
func (s *Service) managesAgentTemplate(ctx context.Context, principal auth.Token, t routing.AgentTemplate, servers map[string]bool) (bool, error) {
	if t.OwnerUserID != nil {
		return principal.UserID != "" && *t.OwnerUserID == principal.UserID, nil
	}
	if isSystem(principal) {
		return true, nil
	}
	c, err := s.routes.WorkloadContainer(ctx, t.ContainerID)
	if errors.Is(err, storeerr.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return servers[c.ServerID], nil
}
