// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"mime/multipart"
	"op-ai-gateway/internal/inference"
	"strconv"
	"strings"
)

// codeImageEditFileIDUnsupported is the code a JSON edit is refused with when one
// of its images is a file_id: a local image server has no file store to resolve
// it against (images.edit_file_id_unsupported).
const codeImageEditFileIDUnsupported = "images.edit_file_id_unsupported"

// codexImageAutoValue is what Codex sends for a size it leaves to the server.
const codexImageAutoValue = "auto"

// stripCodexOnlyImageFields removes from a generations body the fields Codex's
// image tool adds and a local image server (sd-server) does not read: background
// and quality, and size when it is "auto" (not a size sd-server can parse). Every
// other key keeps its value exactly as the client wrote it, so the knobs the
// server does honour (size, n, output_format, output_compression) pass through.
// A body that is not a JSON object is returned as it was. It is applied only to a
// request a token's codex_image_target routed (Target.ViaCodexImageTarget): a
// client that named the model itself gets its body relayed untouched.
func stripCodexOnlyImageFields(raw []byte) []byte {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return raw
	}
	delete(fields, "background")
	delete(fields, "quality")
	var size string
	if v, ok := fields["size"]; ok && json.Unmarshal(v, &size) == nil && size == codexImageAutoValue {
		delete(fields, "size")
	}
	out, err := json.Marshal(fields)
	if err != nil {
		return raw
	}
	return out
}

// jsonEditToMultipart converts a Codex JSON edit into the multipart form a local
// image server or an OpenAI-native upstream (Copilot) reads: each data URL
// becomes a file part (image for one source, image[] for several, in order, like
// buildImageEditBody) and prompt, model, n, output_format, output_compression and
// a size other than "auto" become text fields. quality and background are sent
// too, except when viaCodexTarget is set: the target is a local image server
// that does not read them (stripCodexOnlyImageFields), while an OpenAI-native
// upstream such as Copilot does. A file_id is refused: there is no file store to
// resolve it against.
func jsonEditToMultipart(edit imageEditJSON, viaCodexTarget bool) (body []byte, contentType string, err error) {
	sources := make([]imageEditSource, 0, len(edit.Images))
	for i, img := range edit.Images {
		if img.FileID != "" {
			return nil, "", &inference.Error{Code: codeImageEditFileIDUnsupported, Message: "an image given by file_id cannot be used for this model; send the image as a data URL"}
		}
		src, ok := decodeImageEditDataURL(img.ImageURL)
		if !ok {
			return nil, "", invalidImageEdit("images[" + strconv.Itoa(i) + "].image_url is not valid base64")
		}
		sources = append(sources, src)
	}
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for _, f := range jsonEditFields(edit, viaCodexTarget) {
		if err := mw.WriteField(f[0], f[1]); err != nil {
			return nil, "", err
		}
	}
	field := "image"
	if len(sources) > 1 {
		field = "image[]"
	}
	for _, src := range sources {
		if err := writeImageFilePart(mw, field, imageEditFilenames[src.mediaType], src); err != nil {
			return nil, "", err
		}
	}
	if err := mw.Close(); err != nil {
		return nil, "", err
	}
	return buf.Bytes(), mw.FormDataContentType(), nil
}

// decodeImageEditDataURL reads a data URL parseImageEditJSON accepted (one of the
// three prefixes in imageEditJSONDataURLPrefixes). ok is false for a payload that
// is not base64.
func decodeImageEditDataURL(url string) (imageEditSource, bool) {
	head, payload, found := strings.Cut(url, ";base64,")
	if !found {
		return imageEditSource{}, false
	}
	data, err := base64.StdEncoding.DecodeString(payload)
	if err != nil || len(data) == 0 {
		return imageEditSource{}, false
	}
	return imageEditSource{mediaType: strings.TrimPrefix(head, "data:"), data: data}, true
}

// jsonEditFields lists the text fields of the multipart form jsonEditToMultipart
// writes, in order. See jsonEditToMultipart for which are sent and when.
func jsonEditFields(edit imageEditJSON, viaCodexTarget bool) [][2]string {
	fields := [][2]string{{"model", edit.Model}, {"prompt", edit.Prompt}}
	if edit.N != nil {
		fields = append(fields, [2]string{"n", strconv.Itoa(*edit.N)})
	}
	if edit.Size != "" && edit.Size != codexImageAutoValue {
		fields = append(fields, [2]string{"size", edit.Size})
	}
	if edit.OutputFormat != "" {
		fields = append(fields, [2]string{"output_format", edit.OutputFormat})
	}
	if c := strings.TrimSpace(string(edit.OutputCompression)); c != "" && c != "null" {
		// A JSON string ("70") is written as its text, not with the quotes.
		var unquoted string
		if json.Unmarshal([]byte(c), &unquoted) == nil {
			c = strings.TrimSpace(unquoted)
		}
		fields = append(fields, [2]string{"output_compression", c})
	}
	if !viaCodexTarget {
		if edit.Quality != "" {
			fields = append(fields, [2]string{"quality", edit.Quality})
		}
		if edit.Background != "" {
			fields = append(fields, [2]string{"background", edit.Background})
		}
	}
	return fields
}
