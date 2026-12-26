// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

import type { Translation } from './shared/types';
import type { FilePanelApi } from './files/FilePanel';
import { ChatView } from './chat/ChatView';

// The chat page. The transcript, settings, and stream driver live in ChatStoreProvider
// (mounted above the view switch in App) so a stream keeps running when the user navigates
// away and back; ChatView is the presentation layer over it.
export function Chat({
  t,
  filesApi,
}: Readonly<{
  t: Translation;
  // The file panel's api; given only while the files module is on, which is what
  // shows the panel and its toggle.
  filesApi?: FilePanelApi;
}>) {
  return <ChatView t={t} filesApi={filesApi} />;
}
