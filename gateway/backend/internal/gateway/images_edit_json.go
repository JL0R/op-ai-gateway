// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"strconv"
	"strings"
)

// codeImageEditJSONUnsupported is the code a JSON image edit is refused with when
// its resolved target does not read one: only the ChatGPT backend behind an OpenAI
// subscription account takes an edit as JSON (images.edit_json_unsupported).
const codeImageEditJSONUnsupported = "images.edit_json_unsupported"

// maxImageEditJSONImages is the most source images one JSON edit may carry.
const maxImageEditJSONImages = 16

// imageEditJSONDataURLPrefixes are the data-URL heads an image_url may start
// with: the three image types the ChatGPT backend reads.
var imageEditJSONDataURLPrefixes = []string{
	"data:image/png;base64,",
	"data:image/jpeg;base64,",
	"data:image/webp;base64,",
}

// imageEditJSONRef is one source image of a JSON edit: exactly one of an inline
// data URL or a file id the backend resolves itself.
type imageEditJSONRef struct {
	ImageURL string `json:"image_url"`
	FileID   string `json:"file_id"`
}

// imageEditJSON is the JSON edit body Codex sends to /backend-api/codex/images/edits
// (design 2.1), reduced to what the gateway reads: the routing model and the
// validation fields. Every other key reaches the upstream as the client sent it,
// because a JSON edit is relayed from raw.
type imageEditJSON struct {
	Images     []imageEditJSONRef `json:"images"`
	Prompt     string             `json:"prompt"`
	Model      string             `json:"model"`
	Size       string             `json:"size,omitempty"`
	Quality    string             `json:"quality,omitempty"`
	Background string             `json:"background,omitempty"`
	N          *int               `json:"n,omitempty"`
	// OutputFormat is the image encoding asked for (png, jpeg or webp); the
	// backend's response echoes it.
	OutputFormat string `json:"output_format,omitempty"`
	// Stream is the stream value as the client wrote it, kept raw so a
	// non-boolean is refused like a multipart one rather than failing the parse.
	Stream json.RawMessage `json:"stream,omitempty"`

	raw []byte
}

// parseImageEditJSON reads a JSON edit body and checks what the gateway can check
// without the upstream: a prompt, one to maxImageEditJSONImages images, each
// exactly one of an inline PNG/JPEG/WebP data URL or a file id. The model is not
// required here; validateImageEditRequest asks for it like it does of a form.
func parseImageEditJSON(raw []byte) (imageEditJSON, error) {
	var edit imageEditJSON
	if err := json.Unmarshal(raw, &edit); err != nil {
		return imageEditJSON{}, invalidImageEdit("request body must be a JSON object")
	}
	edit.raw = raw
	if strings.TrimSpace(edit.Prompt) == "" {
		return imageEditJSON{}, invalidImageEdit("prompt is required")
	}
	if n := len(edit.Images); n == 0 || n > maxImageEditJSONImages {
		return imageEditJSON{}, invalidImageEdit(fmt.Sprintf("images must hold 1 to %d entries", maxImageEditJSONImages))
	}
	for i, img := range edit.Images {
		switch {
		case (img.ImageURL == "") == (img.FileID == ""):
			return imageEditJSON{}, invalidImageEdit(fmt.Sprintf("images[%d] must carry exactly one of image_url and file_id", i))
		case img.ImageURL != "" && !isImageEditDataURL(img.ImageURL):
			return imageEditJSON{}, invalidImageEdit(fmt.Sprintf("images[%d].image_url must be a base64 data URL of a PNG, JPEG or WebP image", i))
		}
	}
	return edit, nil
}

func isImageEditDataURL(s string) bool {
	for _, prefix := range imageEditJSONDataURLPrefixes {
		if strings.HasPrefix(s, prefix) && len(s) > len(prefix) {
			return true
		}
	}
	return false
}

// isJSONImageEdit reports whether the request's Content-Type is application/json.
func isJSONImageEdit(contentType string) bool {
	mediaType, _, err := mime.ParseMediaType(contentType)
	return err == nil && mediaType == jsonContentType
}

// streamValue is the stream field as the form's string, so validateImageEditRequest
// judges a JSON edit's stream by the multipart rule: JSON true and false read as
// their text, null as absent, and anything else (a string, a number) keeps its raw
// text, which is no boolean and is refused.
func (e imageEditJSON) streamValue() string {
	if v := strings.TrimSpace(string(e.Stream)); v != "null" {
		return v
	}
	return ""
}

// parseImageEditRequest reads an edit body of either shape into the form the
// handler routes and validates on: a JSON body (Codex's) is parsed by
// parseImageEditJSON and carried in form.json, anything else goes through the
// multipart parse.
func parseImageEditRequest(contentType string, raw []byte) (imageEditForm, error) {
	if !isJSONImageEdit(contentType) {
		return parseImageEditForm(contentType, raw)
	}
	edit, err := parseImageEditJSON(raw)
	if err != nil {
		return imageEditForm{}, err
	}
	return imageEditForm{model: edit.Model, prompt: edit.Prompt, images: len(edit.Images), stream: edit.streamValue(), json: &edit}, nil
}

// multipartEditToJSON converts a client's multipart edit (raw, already parsed into
// form) into the JSON body the ChatGPT backend reads: every non-empty image part
// becomes a data URL, the model, prompt, size, quality, background, n and output_format fields
// are copied, and the mask is dropped (the backend takes none, like Copilot,
// relayImageEdit). raw is needed because the form keeps counts, not file bytes.
func multipartEditToJSON(form imageEditForm, raw []byte) ([]byte, error) {
	out := imageEditJSON{Images: []imageEditJSONRef{}}
	mr := multipart.NewReader(bytes.NewReader(raw), form.boundary)
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, invalidImageEdit(malformedMultipartBodyMessage)
		}
		if err := out.addPart(part); err != nil {
			return nil, err
		}
	}
	return json.Marshal(out)
}

// addPart folds one multipart part into the JSON edit.
func (e *imageEditJSON) addPart(part *multipart.Part) error {
	name := part.FormName()
	switch name {
	case "image", "image[]":
		data, err := io.ReadAll(part)
		if err != nil {
			return invalidImageEdit(malformedMultipartBodyMessage)
		}
		if len(data) == 0 {
			return nil
		}
		mediaType, ok := imageEditPartMediaType(part.Header.Get(contentTypeHeader), data)
		if !ok {
			return invalidImageEdit("an edit image must be a PNG, JPEG or WebP file")
		}
		e.Images = append(e.Images, imageEditJSONRef{ImageURL: "data:" + mediaType + ";base64," + base64.StdEncoding.EncodeToString(data)})
	case "model", "prompt", "size", "quality", "background", "n", "output_format":
		value, err := readImageEditField(part)
		if err != nil {
			return err
		}
		e.setField(name, strings.TrimSpace(value))
	default:
		// The mask and every other field the backend does not read.
		_, err := discardImageEditPart(part)
		return err
	}
	return nil
}

func (e *imageEditJSON) setField(name, value string) {
	switch name {
	case "model":
		e.Model = value
	case "prompt":
		e.Prompt = value
	case "size":
		e.Size = value
	case "quality":
		e.Quality = value
	case "background":
		e.Background = value
	case "output_format":
		e.OutputFormat = value
	case "n":
		if n, err := strconv.Atoi(value); err == nil {
			e.N = &n
		}
	}
}

// imageEditPartMediaType returns the media type a file part is sent under: its own
// declared type when that is one the backend reads, else what its bytes sniff as.
func imageEditPartMediaType(declared string, data []byte) (string, bool) {
	for _, candidate := range []string{declared, http.DetectContentType(data)} {
		mediaType, _, err := mime.ParseMediaType(candidate)
		if err != nil {
			continue
		}
		switch mediaType {
		case "image/png", "image/jpeg", "image/webp":
			return mediaType, true
		}
	}
	return "", false
}
