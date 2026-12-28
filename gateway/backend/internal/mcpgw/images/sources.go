// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package images

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"op-ai-gateway/internal/mcpgw"
	"op-ai-gateway/internal/mcpgw/files"
	"op-ai-gateway/internal/mcpgw/filesrc"
	"op-ai-gateway/internal/safefetch"
	"strings"
	"time"
)

const (
	// sourceFetchTimeout bounds the download of an https source.
	sourceFetchTimeout = 20 * time.Second
	maxSourceRedirects = 5
	maxSourceURLChars  = 2048

	// msgSourceTooLarge refuses a source above the upload limit.
	msgSourceTooLarge = "the image is larger than the upload limit"
)

// source is an edit input: image bytes and their verified media type.
type source struct {
	data []byte
	mime string
}

// sourceTypes are the media types an edit source or mask may have. The bytes are
// sniffed; a label that disagrees with them is refused.
var sourceTypes = map[string]bool{"image/png": true, "image/jpeg": true, "image/webp": true}

// sniffSource is the media type of data when it is one of the allowed images.
func sniffSource(data []byte) (string, bool) {
	t := http.DetectContentType(data[:min(len(data), 512)])
	return t, sourceTypes[t]
}

// resolveSource turns an image or mask argument into bytes: an image id of this
// principal, a chat file reference or a file-area path read through Files, a
// data: URL, or an https URL fetched under the public-address rule. Anything
// else is invalid_arguments. limit is what the call's byte budget has left;
// policy is the instance's save_to policy, which governs an area path
// (filesrc.Resolver).
func (s *Server) resolveSource(ctx context.Context, p mcpgw.Principal, policy, ref string, limit int64) (source, error) {
	ref = strings.TrimSpace(ref)
	if limit <= 0 {
		return source{}, invalid("the images are larger than the upload limit")
	}
	switch {
	case isID(ref):
		src, err := s.load(ctx, p, ref)
		if err == nil && int64(len(src.data)) > limit {
			return source{}, invalid("the images are larger than the upload limit")
		}
		return src, err
	case filesrc.IsChatRef(ref), filesrc.IsAreaPath(ref):
		return s.fileSource(ctx, p, policy, ref, limit)
	case strings.HasPrefix(strings.ToLower(ref), "data:"):
		return s.dataSource(ref, limit)
	case strings.HasPrefix(strings.ToLower(ref), "https://"):
		return s.fetchSource(ctx, ref, limit)
	}
	return source{}, invalid("an image is an image id, a chat file reference, a file-area path, a data: URL or an https URL")
}

// fileSource reads a chat file reference or a file-area path through Files, as
// p and within limit. The file must be a png, jpeg or webp image, by its type
// and by its sniffed bytes alike. A refusal of the files tools keeps their code
// and detail (files.ToolErrorOf); a reference outside its chat and a file
// beyond the budget are invalid_arguments; any other failure is returned as
// an upstream failure.
func (s *Server) fileSource(ctx context.Context, p mcpgw.Principal, policy, ref string, limit int64) (source, error) {
	if s.o.Files == nil {
		return source{}, &failure{codeFilesUnavailable, "this gateway has no chat files or file areas"}
	}
	f, err := s.o.Files.Resolve(ctx, p, policy, ref, limit)
	if err != nil {
		return source{}, fileFailure(err)
	}
	sniffed, ok := sniffSource(f.Data)
	if !ok || sniffed != f.MimeType {
		return source{}, invalid("the file is not a png, jpeg or webp image")
	}
	return source{data: f.Data, mime: sniffed}, nil
}

// fileFailure maps a Resolve error to a tool error, or returns it as itself
// when it is none.
func fileFailure(err error) error {
	switch {
	case errors.Is(err, filesrc.ErrTooLarge):
		return invalid("the images are larger than the upload limit")
	case errors.Is(err, filesrc.ErrNotInChat):
		return invalid(filesrc.ErrNotInChat.Error())
	case errors.Is(err, filesrc.ErrInvalid):
		return invalid(err.Error())
	}
	if res, ok := files.ToolErrorOf(err); ok {
		detail := strings.TrimPrefix(strings.TrimPrefix(text0(res), res.ErrorCode), ": ")
		return &failure{res.ErrorCode, detail}
	}
	return err
}

// text0 is the text of the first block of res.
func text0(res mcpgw.Result) string {
	if len(res.Content) == 0 {
		return ""
	}
	return res.Content[0].Text
}

func (s *Server) dataSource(ref string, limit int64) (source, error) {
	head, payload, ok := strings.Cut(ref[len("data:"):], ",")
	if !ok {
		return source{}, invalid("the data: URL is malformed")
	}
	label, ok := strings.CutSuffix(strings.ToLower(strings.TrimSpace(head)), ";base64")
	if !ok || !sourceTypes[label] {
		return source{}, invalid("a data: URL must be base64 png, jpeg or webp")
	}
	if int64(base64.StdEncoding.DecodedLen(len(payload))) > limit+2 {
		return source{}, invalid(msgSourceTooLarge)
	}
	data, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		if data, err = base64.RawStdEncoding.DecodeString(payload); err != nil {
			return source{}, invalid("the data: URL is not valid base64")
		}
	}
	if int64(len(data)) > limit {
		return source{}, invalid(msgSourceTooLarge)
	}
	sniffed, ok := sniffSource(data)
	if !ok || sniffed != label {
		return source{}, invalid("the data: URL does not hold the image type it names")
	}
	return source{data: data, mime: sniffed}, nil
}

// fetchSource downloads an https image. The client dials only public addresses
// (re-checked on every redirect and against DNS rebinding) and never the
// gateway's own listeners; the body is capped at the upload limit.
func (s *Server) fetchSource(ctx context.Context, ref string, limit int64) (source, error) {
	u, err := url.Parse(ref)
	if err != nil || len(ref) > maxSourceURLChars || u.Scheme != "https" || u.Hostname() == "" || u.User != nil {
		return source{}, invalid("the image URL must be an https URL")
	}
	o := safefetch.Options{
		Resolver:     s.o.Fetch.Resolver,
		DenyAddrs:    s.o.Fetch.DenyAddrs,
		Timeout:      sourceFetchTimeout,
		MaxRedirects: maxSourceRedirects,
		MaxBytes:     limit,
		// Every hop stays https: a redirect cannot downgrade the fetch.
		CheckURL: func(u *url.URL) error {
			if u.Scheme != "https" {
				return safefetch.ErrSchemeNotAllowed
			}
			return nil
		},
		UserAgent: "op-ai-gateway-mcp-images",
	}
	if s.transform != nil {
		o = s.transform(o)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return source{}, invalid("the image URL is not valid")
	}
	req.Header.Set("Accept", "image/png, image/jpeg, image/webp")
	resp, err := safefetch.NewClient(o).Do(req)
	if err != nil {
		return source{}, fetchFailure(ctx, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return source{}, &failure{"fetch_failed", fmt.Sprintf("the server answered HTTP %d", resp.StatusCode)}
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return source{}, fetchFailure(ctx, err)
	}
	sniffed, ok := sniffSource(data)
	if !ok {
		return source{}, invalid("the URL does not serve a png, jpeg or webp image")
	}
	return source{data: data, mime: sniffed}, nil
}

// fetchFailure maps a download error to a tool error. Only its class is kept:
// the error text can carry the resolved address. A cancelled call is returned
// as itself.
func fetchFailure(ctx context.Context, err error) error {
	switch {
	case errors.Is(err, safefetch.ErrAddressNotPublic):
		return &failure{"address_not_public", "the destination is not a public address"}
	case errors.Is(err, safefetch.ErrTooManyRedirects):
		return &failure{"too_many_redirects", "more than 5 redirects"}
	case errors.Is(err, safefetch.ErrInvalidURL), errors.Is(err, safefetch.ErrSchemeNotAllowed):
		return &failure{"invalid_url", "a redirect led to a URL that is not allowed"}
	case errors.Is(err, safefetch.ErrTooLarge):
		return invalid(msgSourceTooLarge)
	}
	if ctx.Err() != nil && !errors.Is(err, context.DeadlineExceeded) {
		return ctx.Err()
	}
	var ne net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()) {
		return &failure{"fetch_failed", "timeout"}
	}
	return &failure{"fetch_failed", "the connection failed"}
}
