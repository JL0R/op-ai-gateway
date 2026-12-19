// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package images

import (
	"bytes"
	"fmt"
	"mime/multipart"
	"net/textproto"
)

// editFilenames is the file name each source type is sent under (the upstream
// reads a part's file name). The keys are exactly sourceTypes.
var editFilenames = map[string]string{
	"image/png":  "image.png",
	"image/jpeg": "image.jpg",
	"image/webp": "image.webp",
}

// editForm is one edit request.
type editForm struct {
	model, prompt, size, outputFormat string
	image                             source
	mask                              *source
}

// buildEditBody renders the multipart body of /v1/images/edits: the model,
// prompt, size and output format fields as they are set, response_format
// b64_json, the image part and the optional mask part.
func buildEditBody(f editForm) (body []byte, contentType string, err error) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fields := [][2]string{{"model", f.model}, {"prompt", f.prompt}, {"response_format", "b64_json"}}
	if f.size != "" {
		fields = append(fields, [2]string{"size", f.size})
	}
	if f.outputFormat != "" {
		fields = append(fields, [2]string{"output_format", f.outputFormat})
	}
	for _, kv := range fields {
		if err := mw.WriteField(kv[0], kv[1]); err != nil {
			return nil, "", err
		}
	}
	if err := writeFilePart(mw, "image", f.image); err != nil {
		return nil, "", err
	}
	if f.mask != nil {
		if err := writeFilePart(mw, "mask", *f.mask); err != nil {
			return nil, "", err
		}
	}
	if err := mw.Close(); err != nil {
		return nil, "", err
	}
	return buf.Bytes(), mw.FormDataContentType(), nil
}

// writeFilePart writes one image as a file part. The header has the canonical
// spelling every client sends (quoted values, name first): sd-server's form
// parser wants exactly that. Every value is a constant, so nothing is escaped.
func writeFilePart(mw *multipart.Writer, field string, img source) error {
	filename, ok := editFilenames[img.mime]
	if !ok {
		return fmt.Errorf("no file name for media type %q", img.mime)
	}
	h := make(textproto.MIMEHeader)
	h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="%s"; filename="%s"`, field, filename))
	h.Set("Content-Type", img.mime)
	part, err := mw.CreatePart(h)
	if err != nil {
		return err
	}
	_, err = part.Write(img.data)
	return err
}
