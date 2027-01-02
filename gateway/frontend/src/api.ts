// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// This module is a barrel: every DTO type + endpoint-method factory used to
// live in one ~3500-line file. They now live in domain modules under ./api/
// (transport primitives, auth, tokens, users, groups, resourceGroups,
// projects, servers, services, models, usage, system, netbird, chat, runtime,
// vendorAccounts); this file re-exports every one of them unchanged and
// composes createPortalApi by spreading each domain's factory. `PortalApi =
// ReturnType<typeof createPortalApi>` stays structurally identical to before
// the split, so every existing `import { X } from '../api'` site keeps
// compiling with no changes.

import { type Fetcher } from './api/transport';
import { authApi } from './api/auth';
import { tokensApi } from './api/tokens';
import { usersApi } from './api/users';
import { groupsApi } from './api/groups';
import { resourceGroupsApi } from './api/resourceGroups';
import { projectsApi } from './api/projects';
import { serversApi } from './api/servers';
import { servicesApi } from './api/services';
import { modelsApi } from './api/models';
import { usageApi } from './api/usage';
import { systemApi } from './api/system';
import { netbirdApi } from './api/netbird';
import { chatApi } from './api/chat';
import { chatSuggestApi } from './api/chatSuggest';
import { runtimeApi } from './api/runtime';
import { vendorAccountsApi } from './api/vendorAccounts';
import { vendorAccountGroupsApi } from './api/vendorAccountGroups';
import { voiceChatApi } from './api/voiceChat';
import { rpcMembersApi } from './api/rpcMembers';
import { binariesApi } from './api/binaries';
import { storageApi } from './api/storage';
import { mirrorApi } from './api/mirror';
import { storageModuleApi } from './api/storageModule';
import { workloadModuleApi } from './api/workloadModule';
import { workloadContainersApi } from './api/workloadContainers';
import { workloadImagesApi } from './api/workloadImages';
import { mcpModuleApi } from './api/mcpModule';
import { agentsModuleApi } from './api/agentsModule';
import { agentsApi } from './api/agents';
import { vaultApi } from './api/vault';
import { mcpServersApi } from './api/mcpServers';
import { oauthApi } from './api/oauth';
import { filesApi } from './api/files';
import { chatGroupsApi } from './api/chatGroups';
import { fileProjectsApi } from './api/fileProjects';

export { PortalApiError, buildQueryString } from './api/transport';

export * from './api/auth';
export * from './api/tokens';
export * from './api/users';
export * from './api/groups';
export * from './api/resourceGroups';
export * from './api/projects';
export * from './api/servers';
export * from './api/services';
export * from './api/models';
export * from './api/usage';
export * from './api/system';
export * from './api/netbird';
export * from './api/chat';
export * from './api/chatSuggest';
export * from './api/runtime';
export * from './api/vendorAccounts';
export * from './api/vendorAccountGroups';
export * from './api/voiceChat';
export * from './api/rpcMembers';
export * from './api/binaries';
export * from './api/gpus';
export * from './api/storage';
export * from './api/storageUpload';
export * from './api/mirror';
export * from './api/storageModule';
export * from './api/workloadContainers';
export * from './api/workloadImages';
export * from './api/mcpServers';
export * from './api/oauth';
export * from './api/files';
export * from './api/chatGroups';
export * from './api/fileProjects';
export { mcpModuleEnabled, mcpModuleState } from './api/mcpModule';
export { agentsModuleEnabled, agentsModuleState } from './api/agentsModule';
export type { AgentsModuleState } from './api/agentsModule';
export * from './api/agents';
export * from './api/vault';
export type {
  AgentSession,
  AgentSessionUsage,
  AgentTemplateRef,
  VaultEntryRef,
} from './api/agentsModule';

export function createPortalApi(fetcher: Fetcher = fetch) {
  return {
    ...authApi(fetcher),
    ...usersApi(fetcher),
    ...tokensApi(fetcher),
    ...groupsApi(fetcher),
    ...resourceGroupsApi(fetcher),
    ...projectsApi(fetcher),
    ...serversApi(fetcher),
    ...servicesApi(fetcher),
    ...modelsApi(fetcher),
    ...usageApi(fetcher),
    ...systemApi(fetcher),
    ...netbirdApi(fetcher),
    ...chatApi(fetcher),
    // Named apart from the spread clients: a bare `suggest` would say nothing on PortalApi.
    chatSuggest: chatSuggestApi(fetcher).suggest,
    ...runtimeApi(fetcher),
    ...vendorAccountsApi(fetcher),
    ...vendorAccountGroupsApi(fetcher),
    ...voiceChatApi(fetcher),
    ...rpcMembersApi(fetcher),
    ...binariesApi(fetcher),
    ...storageApi(fetcher),
    ...mirrorApi(fetcher),
    ...storageModuleApi(fetcher),
    ...workloadModuleApi(fetcher),
    ...workloadContainersApi(fetcher),
    ...workloadImagesApi(fetcher),
    ...mcpModuleApi(fetcher),
    ...agentsModuleApi(fetcher),
    ...agentsApi(fetcher),
    ...vaultApi(fetcher),
    ...mcpServersApi(fetcher),
    ...oauthApi(fetcher),
    ...filesApi(fetcher),
    ...chatGroupsApi(fetcher),
    ...fileProjectsApi(fetcher),
  };
}

// The concrete client shape, so callers (e.g. ChatStoreProvider) can accept a
// `PortalApi` prop rather than re-deriving the return type at each site.
export type PortalApi = ReturnType<typeof createPortalApi>;
