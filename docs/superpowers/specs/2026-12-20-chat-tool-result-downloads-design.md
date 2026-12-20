# Download tool-result images and data in the portal chat — short design

## Intent

The user wants to download images and other data produced by tools in the portal chat. Today:
- An image-mode turn has a download button (`ImageTurn`, via `downloadBinary`).
- A tool result's images (for example from the built-in `generate_image`) show inline under the tool block (`ToolCallBlocks.tsx`, `data-testid="tool-result-images"`) without a download button.
- A tool result's text (search results, JSON and so on) can only be read in the collapsed result block.

## Goals

- **Images:** every image in a tool result gets a download button with the same mechanism and failure handling as `ImageTurn`: `downloadBinary` with an extension-dependent name, and an inline error under that image when the download fails.
- **Text:** a tool result with text gets a download button inside its result block.
  - The file is `.json` with media type `application/json` when the whole result text parses as JSON (object or array), and `.txt` with `text/plain` otherwise.
  - The JSON is saved as the text came, not reformatted.
- **File names** are unique per call: `tool-<server>-<tool>-<callId>` with `-<n>` for the n-th image (1-based), and the extension. Every component is filtered to `[A-Za-z0-9._-]`, like `downloadNameFor`.

## Non-goals

- No download of whole chats.
- No backend change. The stored result already holds the text (cut to 20 000 characters at store time) and the images (as chat-blob urls). The download saves what the chat shows after the refetch.
- No zip of several images.

## Approaches

1. **Reuse `ImageTurn`'s image list for tool images.** Rejected: it carries the refine action and prompt-based alt text, and its names are per turn.
2. **Small download controls in `ToolCallBlocks.tsx` (chosen).**
   - A `ToolResultImages` component with per-image download buttons, using `downloadBinary`.
   - A text download button in the result block, using the existing `downloadText` helper (`shared/download.ts`).
   - A pure helper `toolResultFile(text)` decides the extension and media type.

## Decisions

- **Text-file helper:** `toolResultFile(text: string): { extension: 'json' | 'txt'; mime: string }` in `components/shared/toolResultFile.ts`. `JSON.parse` succeeding on a value that is an object or an array means JSON. Numbers and strings count as text.
- **Name helper:** `toolDownloadName(serverSlug, tool, callId, index | null, extension)`, in the same file.
- **i18n**, DE and EN:
  - `chatDownloadToolResult`: "Ergebnis herunterladen" / "Download result".
  - `chatToolImageDownloadError`: reuse the existing `chatImageDownloadError` if its text fits; otherwise add a key.
  - The image button reuses `chatDownloadImage`.
- **No button while running:** the buttons only appear once a result exists.
- **Live state:** while a run is live, the tool_result event carries only cut text (2 000 characters, images as "[image]") until the canonical refetch. That is acceptable; after the run the stored result is shown and downloaded.

Calls left to the builder: exact layout, test names.
