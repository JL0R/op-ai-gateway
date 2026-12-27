// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"errors"
	"fmt"
	"net/http"
	"op-ai-gateway/internal/account"
	"op-ai-gateway/internal/apierror"
	"op-ai-gateway/internal/areas"
	"op-ai-gateway/internal/mcpconf"
	"op-ai-gateway/internal/mcpgw/files"
	"op-ai-gateway/internal/portal"
)

// The codes of POST /v1/images/edits' own request-shape refusals
// (images_edit_handler.go). Like validateImagesRequest's, they are written
// through writeRequestError as *inference.Error values -- a 400 with the code as
// given -- rather than as sentinel rows in the tables below, so they are
// constants here. model, prompt, stream and response_format reuse the
// generations twin's own codes; these are the edit-specific ones.
const (
	// imagesImageRequired: the edit form carries no source image -- no non-empty
	// part under either `image` or `image[]`, the two spellings OpenAI's clients
	// use.
	imagesImageRequired = "images.image_required"
	// imagesMaskInvalid: the mask cannot be used with this source image -- its
	// size is not the source's, it is larger than the conversion will decode, or
	// it has no transparent pixel, so it selects nothing to edit
	// (convertImageEditMask).
	imagesMaskInvalid = "images.mask_invalid"
	// imagesEditUnsupportedFormat: a mask that is not a readable PNG, or -- when
	// a mask is sent -- a source image that is not a readable PNG or JPEG, which
	// is all sd-server's edit route takes and all the size check can read.
	imagesEditUnsupportedFormat = "images.edit_unsupported_format"
	// imagesSourceUnsupported: an edit bound for an sglang_omni target names its
	// source in a way that target would resolve on its own -- a url or url[] field,
	// an image or image[] part that is no uploaded file -- or carries a part whose
	// Content-Disposition the gateway and the upstream could read differently
	// (sglangOmniEditPartHeader). It is answered after routing, with a usage row.
	imagesSourceUnsupported = "images.source_unsupported"
)

// errRow is one (sentinel -> HTTP response) mapping row consumed by
// writeMappedError. msg is the static response message; a row that must
// surface the underlying error's own text (rather than a fixed string) sets
// msgFn instead, which is called with the matched error to compute the
// message at write time.
type errRow struct {
	err    error
	status int
	code   string
	msg    string
	msgFn  func(err error) string
}

// sharedErrorMap holds sentinel mappings that are IDENTICAL (same HTTP status
// + apierror code + message) across every write*Error mapper in this package
// that handles them today (GW-7). A sentinel that maps differently in even
// one mapper -- store.ErrNotFound (different code per mapper),
// portal.ErrTokenNotFound (portal.token_not_found /
// service.token_not_found / token.not_found), and
// portal.ErrMappingStatusInvalid (mapping.status_invalid /
// model_group.status_invalid) are the known cases -- MUST NOT appear here;
// it stays a per-mapper row in that mapper's own extra list instead. Order
// does not matter: writeMappedError checks a mapper's extra rows before this
// table, so a mapper can still special-case a sentinel that would otherwise
// hit a shared row.
var sharedErrorMap = []errRow{
	{err: portal.ErrStorageModuleDisabled, status: http.StatusConflict, code: codeStorageModuleDisabled, msg: msgStorageModuleDisabled},
	{err: portal.ErrWorkloadModuleDisabled, status: http.StatusConflict, code: codeWorkloadModuleDisabled, msg: msgWorkloadModuleDisabled},
	{err: portal.ErrAgentsModuleDisabled, status: http.StatusConflict, code: codeAgentsModuleDisabled, msg: msgAgentsModuleDisabled},
	{err: portal.ErrMcpModuleDisabled, status: http.StatusConflict, code: codeMcpModuleDisabled, msg: msgMcpModuleDisabled},
	{err: portal.ErrMcpServerNotFound, status: http.StatusNotFound, code: "mcp.server_not_found", msg: "MCP server not found"},
	{err: portal.ErrMcpSlugInvalid, status: http.StatusBadRequest, code: "mcp.slug_invalid", msg: "the slug must be 2 to 32 lowercase letters, digits or hyphens"},
	{err: portal.ErrMcpSlugTaken, status: http.StatusConflict, code: "mcp.slug_taken", msg: "an MCP server with this slug already exists"},
	{err: portal.ErrMcpSlugImmutable, status: http.StatusBadRequest, code: "mcp.slug_immutable", msg: "the slug of an MCP server cannot be changed"},
	{err: portal.ErrMcpKindInvalid, status: http.StatusBadRequest, code: "mcp.kind_invalid", msg: "kind must be builtin_web_search, builtin_images, builtin_files or container and cannot be changed"},
	{err: portal.ErrMcpNameInvalid, status: http.StatusBadRequest, code: "mcp.name_invalid", msg: "the name must be at most 120 bytes"},
	{err: portal.ErrMcpDescriptionInvalid, status: http.StatusBadRequest, code: "mcp.description_invalid", msg: "the description must be at most 2000 bytes"},
	{err: mcpconf.ErrDomainInvalid, status: http.StatusBadRequest, code: "mcp.domain_invalid", msg: "a domain must be a bare host with an optional path prefix (no scheme, port, wildcard or credentials)"},
	{err: mcpconf.ErrSettingsInvalid, status: http.StatusBadRequest, code: "mcp.settings_invalid", msg: "the settings are malformed or a value is out of range"},
	{err: portal.ErrContainerMcpNotLinkable, status: http.StatusBadRequest, code: "container.mcp_not_linkable", msg: "a container of workload type mcp is reached only through /mcp and cannot be linked into a resource group"},
	{err: portal.ErrContainerWorkloadTypeInvalid, status: http.StatusBadRequest, code: "container.workload_type_invalid", msg: "workload_type must be generic, mcp or agent"},
	{err: portal.ErrContainerAgentNotLinkable, status: http.StatusBadRequest, code: "container.agent_not_linkable", msg: "a container of workload type agent is provisioned through its agent template and cannot be linked into a resource group"},
	{err: portal.ErrContainerAgentModeInvalid, status: http.StatusBadRequest, code: "container.agent_mode_invalid", msg: "an agent container is always on_demand and has no port"},
	{err: portal.ErrMcpAgentUnsupported, status: http.StatusBadRequest, code: "mcp.agent_unsupported", msg: "the server's agent does not support MCP servers in containers; update the agent"},
	{err: portal.ErrMcpContainerNotMcp, status: http.StatusBadRequest, code: "mcp.container_not_mcp", msg: "the container definition must have workload type mcp"},
	{err: portal.ErrMcpContainerInUse, status: http.StatusBadRequest, code: "mcp.container_in_use", msg: "this container definition already runs another MCP server (one definition is one MCP server)"},
	{err: portal.ErrMcpContainerImmutable, status: http.StatusBadRequest, code: "mcp.container_immutable", msg: "the container of an MCP server cannot be changed"},
	{err: portal.ErrMcpIdentityTransportInvalid, status: http.StatusBadRequest, code: "mcp.identity_transport_invalid", msg: "identity jwt needs the http transport"},
	{err: portal.ErrMcpPublicURLRequired, status: http.StatusConflict, code: "mcp.public_url_required", msg: "set OP_AI_GATEWAY_PUBLIC_URL to the gateway's public address before using JWT identity or OAuth"},
	{err: portal.ErrOAuthRateLimited, status: http.StatusTooManyRequests, code: "oauth.rate_limited", msg: "too many client registrations from this address; try again later"},
	{err: portal.ErrMcpPerUserNotPinnable, status: http.StatusBadRequest, code: "mcp.per_user_not_pinnable", msg: "a per_user server cannot run on a pinned container definition"},
	{err: portal.ErrMcpCredentialsInvalid, status: http.StatusBadRequest, code: "mcp.credentials_invalid", msg: "a credential field or value is invalid (at most 10 fields; names a-z, 0-9, underscore; env names [A-Z][A-Z0-9_]*, not OP_*, unique and not in the container's env or secrets; a value at most 4096 bytes without control characters other than tab)"},
	{err: portal.ErrMcpCredentialsMissing, status: http.StatusBadRequest, code: "credentials_missing", msg: "a required credential is not set; enter it under My MCP connections"},
	{err: portal.ErrFilesModuleDisabled, status: http.StatusConflict, code: codeFilesModuleDisabled, msg: msgFilesModuleDisabled},
	{err: portal.ErrFilesServerInUse, status: http.StatusConflict, code: codeFilesServerInUse, msg: msgFilesServerInUse},
	{err: portal.ErrFilesServerLacksAreaStore, status: http.StatusConflict, code: "files.server_lacks_area_store", msg: "the server's agent does not declare area_store: storage_areas_dir is not configured, the agent is older than 0.40.0, or it has sent no telemetry since the gateway started"},
	{err: portal.ErrFilesKeyRequired, status: http.StatusConflict, code: "files.key_required", msg: "files need a capture encryption key and a persistent store"},
	{err: portal.ErrExclusiveAreasUnsupported, status: http.StatusConflict, code: "workload.volumes_unavailable", msg: "the default storage server's agent does not take exclusive areas (area_exclusive, ServerAgent 0.41.0 or later)"},
	{err: portal.ErrFilesNoStorageServer, status: http.StatusConflict, code: "files.no_storage_server", msg: noDefaultStorageServerMsg, msgFn: noStorageServerMsg},
	{err: portal.ErrFilesNotFound, status: http.StatusNotFound, code: "files.not_found", msg: "file area not found"},
	{err: portal.ErrFilesQuotaInvalid, status: http.StatusBadRequest, code: "files.quota_invalid", msg: "the quota must be a whole number of bytes, 0 or more"},
	{err: portal.ErrFilesConflict, status: http.StatusConflict, code: "files.conflict", msg: "the file area's settings changed concurrently; read them and try again"},
	{err: portal.ErrFilesRetentionInvalid, status: http.StatusBadRequest, code: "files.retention_invalid", msg: "each retention must be a whole number of seconds, 0 or more, with hourly at least all and daily at least hourly"},
	{err: portal.ErrChatGroupNotFound, status: http.StatusNotFound, code: "chat_groups.not_found", msg: "chat group not found"},
	{err: portal.ErrChatGroupNameTaken, status: http.StatusConflict, code: "chat_groups.name_taken", msg: "a chat group with this name already exists"},
	{err: portal.ErrChatGroupNameInvalid, status: http.StatusBadRequest, code: "chat_groups.name_invalid", msg: "the name must be 1 to 80 characters without control characters"},
	{err: portal.ErrChatGroupChatNotFound, status: http.StatusNotFound, code: "chat_groups.chat_not_found", msg: "a chat was not found"},
	// File projects (service_file_projects.go). A non-member and an unknown id share
	// one not_found; user_not_found is one answer for an unknown user id and for a
	// user outside the caller's candidates; invite_not_found is one answer for every
	// way an invite token can fail.
	{err: portal.ErrFileProjectNotFound, status: http.StatusNotFound, code: "file_projects.not_found", msg: "file project not found"},
	{err: portal.ErrFileProjectForbidden, status: http.StatusForbidden, code: "file_projects.forbidden", msg: "only the owner of the project can do this"},
	{err: portal.ErrFileProjectNameInvalid, status: http.StatusBadRequest, code: "file_projects.name_invalid", msg: "the name must be 1 to 80 characters without control characters"},
	{err: portal.ErrFileProjectNameTaken, status: http.StatusConflict, code: "file_projects.name_taken", msg: "you already own a project with this name"},
	{err: portal.ErrFileProjectRoleInvalid, status: http.StatusBadRequest, code: "file_projects.role_invalid", msg: "the role must be writer or reader"},
	{err: portal.ErrFileProjectUserNotFound, status: http.StatusNotFound, code: "file_projects.user_not_found", msg: "user not found"},
	{err: portal.ErrFileProjectMemberNotFound, status: http.StatusNotFound, code: "file_projects.member_not_found", msg: "the user is not a member of the project"},
	{err: portal.ErrFileProjectAlreadyMember, status: http.StatusConflict, code: "file_projects.already_member", msg: "the user is a member of the project already"},
	{err: portal.ErrFileProjectLastOwner, status: http.StatusConflict, code: "file_projects.last_owner", msg: "the owner of a project cannot be demoted; hand the project over by leaving it"},
	{err: portal.ErrFileProjectEmailInvalid, status: http.StatusBadRequest, code: "file_projects.email_invalid", msg: "the e-mail address is not valid"},
	{err: portal.ErrFileProjectMailUnavailable, status: http.StatusConflict, code: "file_projects.mail_unavailable", msg: "invitations by e-mail need working SMTP settings"},
	{err: portal.ErrFileProjectInviteRateLimited, status: http.StatusTooManyRequests, code: "file_projects.invite_rate_limited", msg: "too many invitations in the last hour; try again later"},
	{err: portal.ErrFileProjectInviteNotFound, status: http.StatusNotFound, code: "file_projects.invite_not_found", msg: "invitation not found"},
	{err: portal.ErrFilesDefaultServerNotAllowed, status: http.StatusBadRequest, code: "files.default_server_not_allowed", msg: "the storage server must be a storage server that allows files and whose agent declares area_store (storage_areas_dir configured)"},
	// The area client's own errors (internal/areas). No phase-1 endpoint returns them
	// yet; they are mapped here so the file tools answer with one status per code.
	{err: areas.ErrInvalidPath, status: http.StatusBadRequest, code: "files.invalid_path", msg: "the path is not valid"},
	{err: areas.ErrInvalidRange, status: http.StatusBadRequest, code: "files.invalid_range", msg: "the offset and length must not be negative"},
	{err: areas.ErrNotFound, status: http.StatusNotFound, code: "files.not_found", msg: "file or folder not found"},
	{err: areas.ErrExists, status: http.StatusConflict, code: "files.exists", msg: "a file or folder already exists at this path"},
	{err: areas.ErrStale, status: http.StatusConflict, code: "files.stale", msg: "the file changed since it was read"},
	{err: areas.ErrReadOnly, status: http.StatusForbidden, code: "files.read_only", msg: "this area is read-only for you"},
	{err: areas.ErrQuota, status: http.StatusInsufficientStorage, code: "files.quota_exceeded", msg: "the file area's quota is used up"},
	{err: areas.ErrTooLarge, status: http.StatusRequestEntityTooLarge, code: "files.too_large", msg: "the file is too large"},
	{err: areas.ErrLeased, status: http.StatusConflict, code: "files.leased", msg: "the file area has one writer at a time and another one holds it"},
	{err: files.ErrEditAmbiguous, status: http.StatusConflict, code: "files.edit_ambiguous", msg: "the text to replace occurs more than once"},
	{err: files.ErrEditNoMatch, status: http.StatusConflict, code: "files.edit_no_match", msg: "the text to replace was not found"},
	{err: areas.ErrUnavailable, status: http.StatusServiceUnavailable, code: "files.storage_unavailable", msg: "the storage server holding the file area is not available"},
	{err: portal.ErrMirrorModuleDisabled, status: http.StatusConflict, code: codeMirrorModuleDisabled, msg: msgMirrorModuleDisabled},
	{err: portal.ErrApplicationNotFound, status: http.StatusNotFound, code: portal.CodeApplicationNotFound, msg: msgApplicationNotFound},
	{err: portal.ErrServerNotFound, status: http.StatusNotFound, code: portal.CodeServerNotFound, msg: msgServerNotFound},
	{err: portal.ErrMappingNotFound, status: http.StatusNotFound, code: portal.CodeMappingNotFound, msg: msgMappingNotFound},
	{err: portal.ErrPathSuffixInvalid, status: http.StatusBadRequest, code: "application.path_suffix_invalid", msg: "path suffix must be a path, not a URL"},
	{err: portal.ErrChatNotFound, status: http.StatusNotFound, code: "portal.chat_not_found", msg: "chat not found"},
	{err: portal.ErrChatTooLarge, status: http.StatusBadRequest, code: "portal.chat_too_large", msg: "chat content is too large"},
	// The three refusals of an inline chat image at a run commit (the extraction
	// into chat_blobs, portal.PrepareChatRun/CommitAssistant). Only the run start
	// can return them to a client; a commit that fails with one ends the run with
	// the generic commit-failure code instead (see commitFailureCode).
	{err: portal.ErrChatBlobTypeUnsupported, status: http.StatusBadRequest, code: "images.blob_type_unsupported", msg: "image must be a base64 data URL of type png, jpeg, webp or gif"},
	{err: portal.ErrChatBlobTooLarge, status: http.StatusBadRequest, code: "images.blob_too_large", msg: "image is too large"},
	{err: portal.ErrChatBlobNotOwned, status: http.StatusBadRequest, code: "images.blob_not_owned", msg: "image reference does not belong to this chat"},
	// A run refused because the stored images its history would carry exceed
	// MaxRunHistoryBytes (portal.PrepareChatRun, before the turn is stored). The
	// thread itself is fine and not lost: the user can remove images or start a
	// new chat, so it is a request refusal like the rows above, not a 5xx.
	{err: portal.ErrChatRunHistoryTooLarge, status: http.StatusBadRequest, code: "portal.chat_run_history_too_large", msg: "the images in this conversation are too large to send to the model"},
	// The serving endpoint's not-found (GET /api/portal/chat-blobs/{id}): no
	// such blob, someone else's, its chat gone, or a type that is not servable --
	// one answer for all of them (no existence leak). A code of its own, not
	// portal.chat_not_found, so a client can tell a missing image from a missing
	// chat.
	{err: portal.ErrChatBlobNotFound, status: http.StatusNotFound, code: "portal.chat_blob_not_found", msg: "image not found"},
	// ErrRunAlreadyActive: writePortalRunError (run start) and
	// writePortalChatError (PUT /chats/{id}, task 9) both refuse an
	// already-active run identically -- 409 portal.chat_run_active -- so this
	// is the row's single definition rather than one per mapper.
	{err: ErrRunAlreadyActive, status: http.StatusConflict, code: "portal.chat_run_active", msg: "a run is already active for this chat"},
	// An approval answer (POST /chats/{id}/approvals) for calls the chat's last
	// answer is not waiting for: none waits, a named call does not, or another
	// answer claimed them first.
	{err: portal.ErrChatNoPendingApproval, status: http.StatusConflict, code: "chat.no_pending_approval", msg: "the chat is not waiting for an approval of these tool calls"},
	// Shared project chats: a save on an older base than the stored one (another
	// member saved, or a run committed, since the caller loaded the chat), a base
	// that is no RFC 3339 time (reusing the generic request validation code), and
	// a prompt to a shared agent chat by a member who did not create it.
	{err: portal.ErrChatStale, status: http.StatusConflict, code: "chat.stale", msg: "the chat changed since you loaded it; reload it and try again"},
	{err: portal.ErrChatBaseInvalid, status: http.StatusBadRequest, code: "request.invalid", msg: "base_updated_at must be an RFC 3339 time"},
	{err: portal.ErrChatAgentCreatorOnly, status: http.StatusForbidden, code: "chat.agent_creator_only", msg: "only the member who started this agent chat can prompt it"},
	{err: account.ErrUserNotFound, status: http.StatusNotFound, code: "admin.user_not_found", msg: "user not found"},
	{err: portal.ErrLimitValidation, status: http.StatusBadRequest, code: "limit.validation_failed", msg: "limit configuration is invalid"},
	// A rejected vendor cost limit: the vendor budget of a user or service and the
	// account limits (PUT .../limits) share this code. Answered after any 404/403 gate.
	{err: portal.ErrVendorLimitInvalid, status: http.StatusBadRequest, code: "vendor_limit.invalid", msg: "a vendor cost limit needs an amount above zero, a currency of EUR or USD, a period of day, week or month, and a tolerance_pct from 0 to 100"},
	{err: portal.ErrGroupNameConflict, status: http.StatusConflict, code: "group.name_conflict", msg: "a group with this name already exists"},
	{err: portal.ErrGroupNameInvalid, status: http.StatusBadRequest, code: "group.name_invalid", msg: "group name is invalid"},
	{err: portal.ErrGroupParentInvalid, status: http.StatusBadRequest, code: "group.parent_invalid", msg: "parent group is invalid"},
	{err: portal.ErrGroupTierInvalid, status: http.StatusBadRequest, code: "group.tier_invalid", msg: "group tier is invalid"},
	{err: portal.ErrGroupForbidden, status: http.StatusForbidden, code: "group.forbidden", msg: "not allowed"},
	{err: portal.ErrProjectNotFound, status: http.StatusNotFound, code: "project.not_found", msg: "project not found"},
	{err: errAgentUnknownServer, status: http.StatusNotFound, code: "agent.unknown_server", msg: "unknown server"},
	{err: portal.ErrPrincipalForbidden, status: http.StatusForbidden, code: portal.CodePrincipalForbidden, msg: notAllowedMsg},
}

// noDefaultStorageServerMsg is the files.no_storage_server message for the
// default placement: the setting is empty, or the server it names fails one of
// placementServer's checks.
const noDefaultStorageServerMsg = "the default storage server is not set or cannot hold file areas now (it needs the storage role, files allowed and an agent that declares area_store)"

// noStorageServerMsg names the project's storage server of a
// portal.ProjectStorageServerError; any other no_storage_server is the default
// placement's message. The HTTP answer and the file tools' detail both use it.
func noStorageServerMsg(err error) string {
	var pe *portal.ProjectStorageServerError
	if errors.As(err, &pe) {
		return fmt.Sprintf("the project's storage server %q cannot hold file areas now; the project owner must choose another one", pe.Server)
	}
	return noDefaultStorageServerMsg
}

// writeMappedError matches err against extra (a mapper's own rows, checked
// first and in order) and then sharedErrorMap, via errors.Is; the first
// matching row's response is written and true is returned.
//
// If nothing matches and fallbackStatus > 0, the generic
// (fallbackStatus, fallbackCode, fallbackMsg) response is written. Passing
// fallbackStatus == 0 writes nothing on a miss instead, so a caller that
// needs a non-trivial fallback -- a dynamic errors.As-typed error, or a side
// effect (logging) that must run only on the unmapped path -- can apply it
// itself after checking the returned bool.
func writeMappedError(w http.ResponseWriter, err error, extra []errRow, fallbackStatus int, fallbackCode, fallbackMsg string) bool {
	for _, row := range extra {
		if errors.Is(err, row.err) {
			msg := row.msg
			if row.msgFn != nil {
				msg = row.msgFn(err)
			}
			writeJSON(w, row.status, apierror.Response(row.code, msg, ""))
			return true
		}
	}
	for _, row := range sharedErrorMap {
		if errors.Is(err, row.err) {
			msg := row.msg
			if row.msgFn != nil {
				msg = row.msgFn(err)
			}
			writeJSON(w, row.status, apierror.Response(row.code, msg, ""))
			return true
		}
	}
	if fallbackStatus > 0 {
		writeJSON(w, fallbackStatus, apierror.Response(fallbackCode, fallbackMsg, ""))
	}
	return false
}
