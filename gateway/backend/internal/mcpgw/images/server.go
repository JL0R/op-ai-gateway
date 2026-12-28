// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

// Package images is the built-in image server of the MCP gateway (kind
// builtin_images): generate_image and edit_image. A tool call is not served
// here; it becomes an ordinary image request of the calling principal through a
// Relay, so the caller's model RBAC, routing, usage, budgets and energy
// accounting apply unchanged. The package keeps the image results as sealed,
// per-principal, expiring ids and fetches edit sources under the public-address
// rule.
package images

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/imagewire"
	"op-ai-gateway/internal/mcpconf"
	"op-ai-gateway/internal/mcpgw"
	"op-ai-gateway/internal/mcpgw/files"
	"op-ai-gateway/internal/mcpgw/filesrc"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/safefetch"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Relay sends the image request as the calling principal: Generate a JSON body
// to the gateway's /v1/images/generations, Edit a multipart body to
// /v1/images/edits. slug names the server instance for the usage attribution.
// status and body are the endpoint's answer; err is a failure to reach it.
type Relay interface {
	Generate(ctx context.Context, p mcpgw.Principal, slug string, jsonBody []byte) (status int, respBody []byte, err error)
	Edit(ctx context.Context, p mcpgw.Principal, slug, contentType string, body []byte) (status int, respBody []byte, err error)
}

// Models lists the gateway model names the token may use for images, and the
// subset that also takes a source image (edit), as its own model listing shows
// them. One call answers both, so a tool listing or a call reads the listing once.
type Models interface {
	ImageModels(ctx context.Context, token auth.Token) (image, edit []string, err error)
}

// Store keeps the image ids. *routing.Store satisfies it.
type Store interface {
	InsertMcpImage(ctx context.Context, img routing.McpImage, limit int) error
	McpImage(ctx context.Context, id string) (routing.McpImage, error)
}

// Sealer seals and opens the stored bytes with the chat blob sealing.
type Sealer interface {
	SealMcpBlob(raw []byte) (keyVersion int, sealed []byte)
	OpenMcpBlob(keyVersion int, sealed []byte) ([]byte, error)
}

// FetchSource configures the address guard of an https edit source: Resolver
// and DenyAddrs go to safefetch; DenyAddrs holds the gateway's own listeners.
type FetchSource struct {
	Resolver  safefetch.Resolver
	DenyAddrs []netip.Addr
}

// Options configure a Server. MaxSourceBytes caps the edit sources of one call
// together (the gateway's image upload limit); Now defaults to time.Now.
type Options struct {
	Relay          Relay
	Models         Models
	Store          Store
	Sealer         Sealer
	Fetch          FetchSource
	MaxSourceBytes int64
	Now            func() time.Time
	// Files reads an edit source given as a chat file reference (blob_...) or
	// a file-area path, as the calling principal and under the instance's
	// save_to policy (an area path under the files rules needs the files
	// grant). nil, as on a gateway without file areas, refuses both as
	// files.module_disabled (filesrc.CodeUnavailable).
	Files filesrc.Resolver
	// Saver writes the result images to the save_to path, under the
	// instance's save_to policy (mcpconf.SaveToOf). nil refuses every save_to
	// as files.module_disabled.
	Saver filesrc.Saver
}

// Server is the built-in image server; it implements mcpgw.Builtin.
type Server struct {
	o Options
	// transform is a test seam (nil in production): tests pass
	// safefetchtest.LoopbackOptions through it to reach httptest servers.
	transform func(safefetch.Options) safefetch.Options
}

var _ mcpgw.Builtin = (*Server)(nil)

// defaultMaxSourceBytes is the source cap when Options gives none.
const defaultMaxSourceBytes = 25 << 20

// New builds the server.
func New(o Options) *Server {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.MaxSourceBytes <= 0 {
		o.MaxSourceBytes = defaultMaxSourceBytes
	}
	return &Server{o: o}
}

const (
	toolGenerate = "generate_image"
	toolEdit     = "edit_image"

	maxPromptChars = 4000
	maxSizeChars   = 32
	maxImages      = 4
)

// The tool error codes of this server.
const (
	codeInvalidArgs      = "invalid_arguments"
	codeModelNotAllowed  = "model_not_allowed"
	codeEditNotSupported = "edit_not_supported"
	codeImageNotFound    = "image_not_found"
	codeFilesUnavailable = filesrc.CodeUnavailable
	codeSaveFailed       = "save_failed"
)

const generateDescription = "Generate one to four images from a text prompt. The result lists an image id per image; pass an id as the image of edit_image to change it. " +
	"save_to saves the images into the file area as well."

const editDescription = "Edit an image with a text prompt. The image is an image id from an earlier result, a chat file reference (blob_...), " +
	"a file-area path such as /me/photo.png, a data: URL (png, jpeg or webp) or an https URL of a public image. The mask takes the same forms. " +
	"save_to saves the result into the file area as well."

// saveToDescription is the save_to argument of both tools.
const saveToDescription = "A file-area path such as /me/images/cat.png: the image is saved there as well; " +
	"with several images the second goes to cat-2.png, the third to cat-3.png and so on. An existing file is never overwritten."

// schemaOf renders the input schema of a tool; models, when set, is the enum of
// the model argument.
func schemaOf(edit bool, models []string) json.RawMessage {
	model := map[string]any{"type": "string", "description": "The image model; the instance default when omitted."}
	if len(models) > 0 {
		model["enum"] = models
	}
	props := map[string]any{
		"prompt":  map[string]any{"type": "string", "minLength": 1, "maxLength": maxPromptChars, "description": "What to draw."},
		"model":   model,
		"size":    map[string]any{"type": "string", "maxLength": maxSizeChars, "description": "The image size, for example 1024x1024, when the model allows it."},
		"save_to": map[string]any{"type": "string", "description": saveToDescription},
	}
	required := []string{"prompt"}
	if edit {
		ref := "An image id (img_...), a chat file reference (blob_...), a file-area path (/me/...), a data: URL (png, jpeg, webp) or an https URL."
		props["image"] = map[string]any{"type": "string", "description": ref}
		props["mask"] = map[string]any{"type": "string", "description": "Optional mask, in the same forms as image."}
		props["output_format"] = map[string]any{"type": "string", "enum": []string{"png", "jpeg"}, "description": "The output format (default png)."}
		required = []string{"prompt", "image"}
	} else {
		props["n"] = map[string]any{"type": "integer", "minimum": 1, "maximum": maxImages, "description": "How many images (default 1)."}
		props["output_format"] = map[string]any{"type": "string", "enum": []string{"png", "jpeg", "webp"}, "description": "The output format (default png)."}
	}
	raw, _ := json.Marshal(map[string]any{
		"type": "object", "properties": props, "required": required,
	})
	return raw
}

// Tools lists generate_image and edit_image. The model enum is built for this
// caller: the models it may use, narrowed to the instance's list. A caller that
// may use none still sees the tools; calling them gives model_not_allowed.
func (s *Server) Tools(ctx context.Context, p mcpgw.Principal, srv routing.McpServer) ([]mcpgw.Tool, error) {
	set, err := settingsOf(srv)
	if err != nil {
		return nil, err
	}
	gen, edit, err := s.allowed(ctx, p, set)
	if err != nil {
		slog.WarnContext(ctx, "mcp images: listing the usable models failed", "server", srv.Slug, "error", err)
	}
	return []mcpgw.Tool{{
		Name: toolGenerate, Title: "Generate image", Description: generateDescription,
		InputSchema: schemaOf(false, gen),
	}, {
		Name: toolEdit, Title: "Edit image", Description: editDescription,
		InputSchema: schemaOf(true, edit),
	}}, nil
}

// Call runs a tool as the caller. A usage error, a refused model, a source that
// cannot be used and a failure of the image request are tool errors; anything
// else (a store or sealing failure, an unreachable gateway) is returned as an
// upstream failure.
func (s *Server) Call(ctx context.Context, p mcpgw.Principal, srv routing.McpServer, tool string, args json.RawMessage) (mcpgw.Result, error) {
	var res mcpgw.Result
	var err error
	switch tool {
	case toolGenerate:
		res, err = s.generate(ctx, p, srv, args)
	case toolEdit:
		res, err = s.edit(ctx, p, srv, args)
	default:
		return mcpgw.ToolError("unknown_tool", ""), nil
	}
	var f *failure
	if errors.As(err, &f) {
		return mcpgw.ToolError(f.code, f.detail), nil
	}
	return res, err
}

// failure is a tool error raised deep in a call.
type failure struct{ code, detail string }

func (f *failure) Error() string { return f.code + ": " + f.detail }

func invalid(detail string) *failure { return &failure{codeInvalidArgs, detail} }

func settingsOf(srv routing.McpServer) (mcpconf.ImagesSettings, error) {
	v, err := mcpconf.ParseSettings(mcpconf.KindImages, srv.Settings)
	if err != nil {
		return mcpconf.ImagesSettings{}, err
	}
	set, ok := v.(mcpconf.ImagesSettings)
	if !ok {
		return mcpconf.ImagesSettings{}, mcpconf.ErrSettingsInvalid
	}
	return set, nil
}

// allowed is the models the caller may use on this instance, for images and for
// edits: its own usable models, narrowed to the instance's list when that is
// set, in the listing's order. The listing is read once.
func (s *Server) allowed(ctx context.Context, p mcpgw.Principal, set mcpconf.ImagesSettings) (image, edit []string, err error) {
	if s.o.Models == nil {
		return nil, nil, errors.New("images: no model listing configured")
	}
	image, edit, err = s.o.Models.ImageModels(ctx, p.Token)
	if err != nil {
		return nil, nil, err
	}
	if len(set.Models) == 0 {
		return image, edit, nil
	}
	listed := make(map[string]bool, len(set.Models))
	for _, m := range set.Models {
		listed[m] = true
	}
	narrow := func(in []string) []string {
		out := make([]string, 0, len(in))
		for _, m := range in {
			if listed[m] {
				out = append(out, m)
			}
		}
		return out
	}
	return narrow(image), narrow(edit), nil
}

// pick resolves the model of a call. requested is the argument; with none the
// instance default is used when the caller may use it, else the first usable
// model. For an edit a usable model without edit support is edit_not_supported.
func (s *Server) pick(ctx context.Context, p mcpgw.Principal, set mcpconf.ImagesSettings, requested string, edit bool) (string, error) {
	imgModels, editModels, err := s.allowed(ctx, p, set)
	if err != nil {
		return "", err
	}
	usable := imgModels
	if edit {
		usable = editModels
	}
	if requested != "" {
		switch {
		case !contains(imgModels, requested):
			return "", &failure{codeModelNotAllowed, ""}
		case !contains(usable, requested):
			return "", &failure{codeEditNotSupported, ""}
		}
		return requested, nil
	}
	if len(usable) == 0 {
		if edit && len(imgModels) > 0 {
			return "", &failure{codeEditNotSupported, ""}
		}
		return "", &failure{codeModelNotAllowed, ""}
	}
	if set.DefaultModel != "" && contains(usable, set.DefaultModel) {
		return set.DefaultModel, nil
	}
	return usable[0], nil
}

func contains(list []string, v string) bool {
	for _, m := range list {
		if m == v {
			return true
		}
	}
	return false
}

// common are the arguments both tools take. Unknown fields are ignored, like
// the other built-ins do.
type common struct {
	Prompt       string `json:"prompt"`
	Model        string `json:"model"`
	Size         string `json:"size"`
	OutputFormat string `json:"output_format"`
	// SaveTo carries the tag mcpgw.SavesFile decodes, so the approval and the
	// tool agree on whether a call saves.
	SaveTo string `json:"save_to"`
}

// check validates the shared arguments against the output formats the tool offers.
func (c *common) check(formats ...string) *failure {
	if n := utf8.RuneCountInString(c.Prompt); strings.TrimSpace(c.Prompt) == "" || n > maxPromptChars {
		return invalid("prompt must be 1 to 4000 characters")
	}
	if utf8.RuneCountInString(c.Size) > maxSizeChars {
		return invalid("size is too long")
	}
	if c.OutputFormat != "" && !contains(formats, c.OutputFormat) {
		return invalid("output_format must be " + strings.Join(formats, " or "))
	}
	return nil
}

// checkSaveTo refuses a save_to that cannot be saved to before anything is
// generated: one that is not a file-area path or names no file, and any
// save_to on a server without a Saver. An empty save_to saves nothing.
func (s *Server) checkSaveTo(saveTo string) *failure {
	if saveTo == "" {
		return nil
	}
	if !filesrc.IsAreaPath(saveTo) || !mcpgw.ValidFileName(path.Base(saveTo)) || strings.HasSuffix(saveTo, "/") {
		return invalid("save_to must be a file-area path that names a file, such as /me/image.png")
	}
	if s.o.Saver == nil {
		return &failure{codeFilesUnavailable, "this gateway cannot save into a file area"}
	}
	return nil
}

// checkSaveAccess refuses a save_to the instance's save_to policy cannot
// write (under the files rules: no files grant) before anything is generated,
// so a save that cannot happen bills no generation. Without save_to, or
// without a Saver (checkSaveTo refused that already), it is nil.
func (s *Server) checkSaveAccess(ctx context.Context, p mcpgw.Principal, srv routing.McpServer, saveTo string) error {
	if saveTo == "" || s.o.Saver == nil {
		return nil
	}
	if err := s.o.Saver.AreaAccess(ctx, p, mcpconf.SaveToOf(srv.Kind, srv.Settings)); err != nil {
		return fileFailure(err)
	}
	return nil
}

func (s *Server) generate(ctx context.Context, p mcpgw.Principal, srv routing.McpServer, raw json.RawMessage) (mcpgw.Result, error) {
	var a struct {
		common
		N *int `json:"n"`
	}
	if len(raw) > 0 && json.Unmarshal(raw, &a) != nil {
		return mcpgw.Result{}, invalid("the arguments are malformed")
	}
	if f := a.check("png", "jpeg", "webp"); f != nil {
		return mcpgw.Result{}, f
	}
	if a.N != nil && (*a.N < 1 || *a.N > maxImages) {
		return mcpgw.Result{}, invalid("n must be 1 to 4")
	}
	if f := s.checkSaveTo(a.SaveTo); f != nil {
		return mcpgw.Result{}, f
	}
	if err := s.checkSaveAccess(ctx, p, srv, a.SaveTo); err != nil {
		return mcpgw.Result{}, err
	}
	set, err := settingsOf(srv)
	if err != nil {
		return mcpgw.Result{}, err
	}
	model, err := s.pick(ctx, p, set, a.Model, false)
	if err != nil {
		return mcpgw.Result{}, err
	}
	body := struct {
		Model          string `json:"model"`
		Prompt         string `json:"prompt"`
		ResponseFormat string `json:"response_format"`
		N              int    `json:"n,omitempty"`
		Size           string `json:"size,omitempty"`
		OutputFormat   string `json:"output_format,omitempty"`
	}{Model: model, Prompt: a.Prompt, ResponseFormat: "b64_json", Size: a.Size, OutputFormat: a.OutputFormat}
	if a.N != nil {
		body.N = *a.N
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return mcpgw.Result{}, err
	}
	status, resp, err := s.o.Relay.Generate(ctx, p, srv.Slug, payload)
	if err != nil {
		return mcpgw.Result{}, err
	}
	return s.result(ctx, p, srv, model, a.SaveTo, status, resp)
}

func (s *Server) edit(ctx context.Context, p mcpgw.Principal, srv routing.McpServer, raw json.RawMessage) (mcpgw.Result, error) {
	var a struct {
		common
		Image string `json:"image"`
		Mask  string `json:"mask"`
	}
	if len(raw) > 0 && json.Unmarshal(raw, &a) != nil {
		return mcpgw.Result{}, invalid("the arguments are malformed")
	}
	if f := a.check("png", "jpeg"); f != nil {
		return mcpgw.Result{}, f
	}
	if strings.TrimSpace(a.Image) == "" {
		return mcpgw.Result{}, invalid("image is required")
	}
	if f := s.checkSaveTo(a.SaveTo); f != nil {
		return mcpgw.Result{}, f
	}
	if err := s.checkSaveAccess(ctx, p, srv, a.SaveTo); err != nil {
		return mcpgw.Result{}, err
	}
	set, err := settingsOf(srv)
	if err != nil {
		return mcpgw.Result{}, err
	}
	model, err := s.pick(ctx, p, set, a.Model, true)
	if err != nil {
		return mcpgw.Result{}, err
	}
	// The sources of one call share one byte budget: together they cannot exceed
	// what the edit endpoint reads.
	// An area path is read under the instance's save_to policy, as a save is
	// written under it.
	policy := mcpconf.SaveToOf(srv.Kind, srv.Settings)
	img, err := s.resolveSource(ctx, p, policy, a.Image, s.o.MaxSourceBytes)
	if err != nil {
		return mcpgw.Result{}, err
	}
	var mask *source
	if strings.TrimSpace(a.Mask) != "" {
		m, err := s.resolveSource(ctx, p, policy, a.Mask, s.o.MaxSourceBytes-int64(len(img.data)))
		if err != nil {
			return mcpgw.Result{}, err
		}
		mask = &m
	}
	body, contentType, err := buildEditBody(editForm{
		model: model, prompt: a.Prompt, size: a.Size, outputFormat: a.OutputFormat, image: img, mask: mask,
	})
	if err != nil {
		return mcpgw.Result{}, err
	}
	status, resp, err := s.o.Relay.Edit(ctx, p, srv.Slug, contentType, body)
	if err != nil {
		return mcpgw.Result{}, err
	}
	return s.result(ctx, p, srv, model, a.SaveTo, status, resp)
}

// result turns the endpoint's answer into the tool result: a failure carries the
// chat's wording for it (the error code of the envelope, else the status line);
// a success is one text block (model, count, image ids, and the save lines when
// saveTo is set) and one image block per image, with no structured content.
func (s *Server) result(ctx context.Context, p mcpgw.Principal, srv routing.McpServer, model, saveTo string, status int, body []byte) (mcpgw.Result, error) {
	if status < 200 || status > 299 {
		line := strconv.Itoa(status) + " " + http.StatusText(status)
		return mcpgw.ToolError(imagewire.UpstreamErrorCode(body, line), ""), nil
	}
	var decoded imagewire.Response
	if err := json.Unmarshal(body, &decoded); err != nil {
		return mcpgw.Result{}, errImageResponseUnreadable
	}
	if !slices.ContainsFunc(decoded.Data, func(item imagewire.Item) bool { return item.B64JSON != "" }) {
		// The chat's codes, in the order PartsFrom checks them.
		return mcpgw.ToolError(imagewire.NoImageMessage, ""), nil
	}
	mimeType, err := imagewire.MediaType(decoded.OutputFormat)
	if err != nil {
		return mcpgw.ToolError(err.Error(), ""), nil
	}
	blocks, ids, err := s.keepImages(ctx, p, srv, mimeType, decoded.Data)
	if err != nil {
		return mcpgw.Result{}, err
	}
	text := fmt.Sprintf("model: %s\ncount: %d\nimage ids: %s", model, len(blocks), keptIDsText(ids, len(blocks)))
	if saveTo != "" {
		text += s.save(ctx, p, srv, saveTo, blocks)
	}
	return mcpgw.Result{Content: append([]mcpgw.Content{{Type: "text", Text: text}}, blocks...)}, nil
}

// errImageResponseUnreadable is the error of an image response that does not
// decode.
var errImageResponseUnreadable = errors.New("the image response is not readable")

// keepImages decodes the response's images into image blocks and keeps each
// under an image id, in order. When keeping one fails, the images exist and
// were billed: they are handed over without an id. The ids kept before the
// failure are all listed, so no stored row is left that the caller was not
// told about.
func (s *Server) keepImages(ctx context.Context, p mcpgw.Principal, srv routing.McpServer, mimeType string, data []imagewire.Item) (blocks []mcpgw.Content, ids []string, err error) {
	keeping := true
	for _, item := range data {
		if item.B64JSON == "" {
			continue
		}
		raw, err := base64.StdEncoding.DecodeString(item.B64JSON)
		if err != nil {
			return nil, nil, errImageResponseUnreadable
		}
		blocks = append(blocks, mcpgw.Content{Type: "image", Data: raw, MimeType: mimeType})
		if !keeping {
			continue
		}
		id, err := s.keep(ctx, p, srv, mimeType, raw)
		if err != nil {
			slog.ErrorContext(ctx, "mcp images: keeping an image id failed", "server", srv.Slug, "error", err)
			keeping = false
			continue
		}
		ids = append(ids, id)
	}
	return blocks, ids, nil
}

// keptIDsText lists the kept image ids of a result of n images, saying how
// many could not be kept.
func keptIDsText(ids []string, n int) string {
	switch {
	case len(ids) == 0:
		return "none (the images could not be kept)"
	case len(ids) < n:
		return strings.Join(ids, ", ") + fmt.Sprintf(" (%d of %d images could not be kept)", n-len(ids), n)
	}
	return strings.Join(ids, ", ")
}

// save writes each result image to the file area: image 1 at saveTo, image k
// at numberedPath(saveTo, k), each through the Saver under the instance's
// save_to policy, as its own file with the generated image's type. It returns
// the lines the result text gains: "saved: <paths>" with the paths actually
// written (a conflict copy's when a file appeared meanwhile), then one
// "save_error: <path>: <code>: <detail>" per image that was not saved. A
// refusal is the files tools' own answer (files.ToolErrorOf); any other
// failure is logged and named only save_failed. A failed save neither fails
// the call nor stops the images after it.
func (s *Server) save(ctx context.Context, p mcpgw.Principal, srv routing.McpServer, saveTo string, blocks []mcpgw.Content) string {
	policy := mcpconf.SaveToOf(srv.Kind, srv.Settings)
	var saved, failed []string
	for i, b := range blocks {
		target := numberedPath(saveTo, i+1)
		f := filesrc.File{Data: b.Data, MimeType: b.MimeType, Name: path.Base(target)}
		written, err := s.o.Saver.Save(ctx, p, policy, target, f)
		switch res, refused := files.ToolErrorOf(err); {
		case err == nil:
			saved = append(saved, mcpgw.OneLine(written))
		case refused && len(res.Content) > 0:
			failed = append(failed, mcpgw.OneLine("save_error: "+target+": "+res.Content[0].Text))
		default:
			slog.WarnContext(ctx, "mcp images: saving an image failed", "server", srv.Slug, "error", err)
			failed = append(failed, mcpgw.OneLine("save_error: "+target+": "+codeSaveFailed+": the image could not be saved"))
		}
	}
	var sb strings.Builder
	if len(saved) > 0 {
		sb.WriteString("\nsaved: " + strings.Join(saved, ", "))
	}
	for _, line := range failed {
		sb.WriteString("\n" + line)
	}
	return sb.String()
}

// numberedPath is the save path of image k of a result: p itself for the
// first, else p with "-k" before the extension of its base name (/me/a.png
// gives /me/a-2.png, /me/a.tar.gz /me/a.tar-2.gz, /me/a /me/a-2). A base name
// that is all extension, such as .hidden, takes the suffix at its end.
func numberedPath(p string, k int) string {
	if k <= 1 {
		return p
	}
	dir, base := path.Split(p)
	ext := path.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	if stem == "" {
		stem, ext = base, ""
	}
	return dir + stem + "-" + strconv.Itoa(k) + ext
}
