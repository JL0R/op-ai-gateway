// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package images

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"op-ai-gateway/internal/auth"
	"op-ai-gateway/internal/mcpconf"
	"op-ai-gateway/internal/mcpgw"
	"op-ai-gateway/internal/mcpgw/files"
	"op-ai-gateway/internal/mcpgw/filesrc"
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/safefetch"
	"op-ai-gateway/internal/safefetch/safefetchtest"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

var (
	pngBytes  = append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte{1}, 32)...)
	jpegBytes = append([]byte("\xff\xd8\xff\xe0"), bytes.Repeat([]byte{2}, 32)...)
	webpBytes = append([]byte("RIFF\x24\x00\x00\x00WEBPVP8 "), bytes.Repeat([]byte{3}, 32)...)
	gifBytes  = append([]byte("GIF89a"), bytes.Repeat([]byte{4}, 32)...)
)

func dataURL(mimeType string, raw []byte) string {
	return "data:" + mimeType + ";base64," + base64.StdEncoding.EncodeToString(raw)
}

// fakeRelay records the requests and answers with a canned response.
type fakeRelay struct {
	mu          sync.Mutex
	gen         [][]byte
	edit        []byte
	editType    string
	slugs       []string
	status      int
	body        string
	err         error
	principals  []mcpgw.Principal
	generations int
}

func (f *fakeRelay) answer() (int, []byte, error) {
	if f.err != nil {
		return 0, nil, f.err
	}
	status := f.status
	if status == 0 {
		status = 200
	}
	body := f.body
	if body == "" {
		body = okBody("png", pngBytes, jpegBytes)
	}
	return status, []byte(body), nil
}

func (f *fakeRelay) Generate(_ context.Context, p mcpgw.Principal, slug string, body []byte) (int, []byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gen, f.slugs, f.principals = append(f.gen, body), append(f.slugs, slug), append(f.principals, p)
	f.generations++
	return f.answer()
}

func (f *fakeRelay) Edit(_ context.Context, p mcpgw.Principal, slug, contentType string, body []byte) (int, []byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.edit, f.editType, f.slugs, f.principals = body, contentType, append(f.slugs, slug), append(f.principals, p)
	return f.answer()
}

func okBody(format string, images ...[]byte) string {
	items := make([]map[string]string, 0, len(images))
	for _, im := range images {
		items = append(items, map[string]string{"b64_json": base64.StdEncoding.EncodeToString(im)})
	}
	raw, _ := json.Marshal(map[string]any{"created": 1, "output_format": format, "data": items})
	return string(raw)
}

type fakeModels struct {
	image, edit []string
	err         error
	calls       int
}

func (m *fakeModels) ImageModels(_ context.Context, _ auth.Token) ([]string, []string, error) {
	m.calls++
	return m.image, m.edit, m.err
}

// xorSealer seals with a one-byte key and reports key version 1, like the
// cipher does.
type xorSealer struct{}

func (xorSealer) SealMcpBlob(raw []byte) (int, []byte) {
	out := make([]byte, len(raw))
	for i, b := range raw {
		out[i] = b ^ 0x5a
	}
	return 1, out
}

func (xorSealer) OpenMcpBlob(version int, sealed []byte) ([]byte, error) {
	if version != 1 {
		return nil, errors.New("unknown key version")
	}
	_, out := xorSealer{}.SealMcpBlob(sealed)
	return out, nil
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type env struct {
	s     *Server
	relay *fakeRelay
	store *routing.MemoryStore
	clock *clock
	srv   routing.McpServer
}

func userPrincipal(id string) mcpgw.Principal {
	return mcpgw.Principal{Token: auth.Token{ID: "tok_" + id, UserID: id}}
}

func newEnv(t *testing.T, settings string, models *fakeModels) *env {
	t.Helper()
	e := &env{relay: &fakeRelay{}, store: routing.NewMemoryStore(), clock: &clock{t: time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)}}
	e.s = New(Options{Relay: e.relay, Models: models, Store: e.store, Sealer: xorSealer{}, MaxSourceBytes: 1 << 20, Now: e.clock.now})
	e.srv = routing.McpServer{ID: "srv_img", Slug: "images", Name: "Images", Kind: mcpconf.KindImages, Enabled: true, Settings: json.RawMessage(settings)}
	if _, err := e.store.CreateMcpServer(context.Background(), e.srv); err != nil { // image ids belong to a server row
		t.Fatal(err)
	}
	return e
}

func (e *env) call(t *testing.T, p mcpgw.Principal, tool, args string) mcpgw.Result {
	t.Helper()
	res, err := e.s.Call(context.Background(), p, e.srv, tool, json.RawMessage(args))
	if err != nil {
		t.Fatalf("%s: %v", tool, err)
	}
	return res
}

func text(res mcpgw.Result) string {
	if len(res.Content) == 0 {
		return ""
	}
	return res.Content[0].Text
}

func wantToolError(t *testing.T, res mcpgw.Result, code string) {
	t.Helper()
	if !res.IsError || res.ErrorCode != code {
		t.Fatalf("result = %+v, want tool error %q", res, code)
	}
}

var models = &fakeModels{image: []string{"flux", "sdxl"}, edit: []string{"flux"}}

var idsLine = regexp.MustCompile(`image ids: (img_[0-9a-f]{24}(?:, img_[0-9a-f]{24})*)$`)

func TestToolsBuildTheModelEnumPerCaller(t *testing.T) {
	e := newEnv(t, `{"models":["sdxl","flux","other"]}`, models)
	tools, err := e.s.Tools(context.Background(), userPrincipal("a"), e.srv)
	if err != nil || len(tools) != 2 || tools[0].Name != "generate_image" || tools[1].Name != "edit_image" {
		t.Fatalf("tools = %+v, %v", tools, err)
	}
	enum := func(tool mcpgw.Tool) []string {
		var sch struct {
			Properties struct {
				Model struct {
					Enum []string `json:"enum"`
				} `json:"model"`
			} `json:"properties"`
		}
		if err := json.Unmarshal(tool.InputSchema, &sch); err != nil {
			t.Fatal(err)
		}
		return sch.Properties.Model.Enum
	}
	for _, tool := range tools {
		// the arguments are decoded leniently: unknown fields are ignored
		if bytes.Contains(tool.InputSchema, []byte("additionalProperties")) {
			t.Errorf("%s schema claims additionalProperties: %s", tool.Name, tool.InputSchema)
		}
	}
	if got := enum(tools[0]); !slices.Equal(got, []string{"flux", "sdxl"}) {
		t.Fatalf("generate enum = %v, want the usable models of the instance list (\"other\" is not usable)", got)
	}
	if got := enum(tools[1]); !slices.Equal(got, []string{"flux"}) {
		t.Fatalf("edit enum = %v", got)
	}
	// A caller with no usable model still sees the tools, without an enum.
	none := newEnv(t, `{}`, &fakeModels{})
	tools, err = none.s.Tools(context.Background(), userPrincipal("a"), none.srv)
	if err != nil || len(tools) != 2 || enum(tools[0]) != nil {
		t.Fatalf("tools without usable models = %+v, %v", tools, err)
	}
}

func TestGenerateImage(t *testing.T) {
	e := newEnv(t, `{"default_model":"sdxl"}`, models)
	p := userPrincipal("a")

	for name, args := range map[string]string{
		"empty prompt":    `{"prompt":""}`,
		"blank prompt":    `{"prompt":"   "}`,
		"too long":        fmt.Sprintf(`{"prompt":%q}`, strings.Repeat("x", 4001)),
		"n too large":     `{"prompt":"cat","n":5}`,
		"n zero":          `{"prompt":"cat","n":0}`,
		"format":          `{"prompt":"cat","output_format":"gif"}`,
		"wrong type":      `{"prompt":5}`,
		"size too long":   fmt.Sprintf(`{"prompt":"cat","size":%q}`, strings.Repeat("1", 33)),
		"not an object":   `[]`,
		"model not valid": `{"prompt":"cat","model":"dall-e"}`,
	} {
		t.Run("refuses "+name, func(t *testing.T) {
			res := e.call(t, p, "generate_image", args)
			want := "invalid_arguments"
			if name == "model not valid" {
				want = "model_not_allowed"
			}
			wantToolError(t, res, want)
			if e.relay.generations != 0 {
				t.Fatal("the relay was called for a refused call")
			}
		})
	}

	t.Run("the 4000th character is allowed", func(t *testing.T) {
		res := e.call(t, p, "generate_image", fmt.Sprintf(`{"prompt":%q}`, strings.Repeat("é", 4000)))
		if res.IsError {
			t.Fatalf("result = %+v", res)
		}
	})

	t.Run("result", func(t *testing.T) {
		e.relay.gen = nil
		e.relay.body = okBody("jpeg", pngBytes, jpegBytes)
		res := e.call(t, p, "generate_image", `{"prompt":"a cat","n":2,"size":"512x512","output_format":"jpeg","extra":true}`)
		if res.IsError || res.Structured != nil || len(res.Content) != 3 {
			t.Fatalf("result = %+v", res)
		}
		head := text(res)
		m := idsLine.FindStringSubmatch(head)
		if m == nil || !strings.HasPrefix(head, "model: sdxl\ncount: 2\nimage ids: ") {
			t.Fatalf("text = %q", head)
		}
		for i, b := range [][]byte{pngBytes, jpegBytes} {
			c := res.Content[i+1]
			if c.Type != "image" || c.MimeType != "image/jpeg" || !bytes.Equal(c.Data, b) {
				t.Fatalf("block %d = %+v", i+1, c)
			}
		}
		var sent map[string]any
		if err := json.Unmarshal(e.relay.gen[0], &sent); err != nil {
			t.Fatal(err)
		}
		want := map[string]any{"model": "sdxl", "prompt": "a cat", "response_format": "b64_json", "n": float64(2), "size": "512x512", "output_format": "jpeg"}
		if fmt.Sprint(sent) != fmt.Sprint(want) {
			t.Fatalf("body = %v, want %v", sent, want)
		}
		if e.relay.slugs[len(e.relay.slugs)-1] != "images" {
			t.Fatalf("slugs = %v", e.relay.slugs)
		}
	})

	t.Run("only the set fields are sent", func(t *testing.T) {
		e.relay.gen = nil
		e.relay.body = ""
		e.call(t, p, "generate_image", `{"prompt":"a cat","model":"flux"}`)
		if got := string(e.relay.gen[0]); got != `{"model":"flux","prompt":"a cat","response_format":"b64_json"}` {
			t.Fatalf("body = %s", got)
		}
	})

	t.Run("the instance default needs to be usable", func(t *testing.T) {
		e := newEnv(t, `{"default_model":"gone"}`, models)
		e.call(t, p, "generate_image", `{"prompt":"a cat"}`)
		if !strings.Contains(string(e.relay.gen[0]), `"model":"flux"`) {
			t.Fatalf("body = %s, want the first usable model", e.relay.gen[0])
		}
	})

	t.Run("no usable model", func(t *testing.T) {
		none := newEnv(t, `{}`, &fakeModels{})
		wantToolError(t, none.call(t, p, "generate_image", `{"prompt":"a cat"}`), "model_not_allowed")
		if none.relay.generations != 0 {
			t.Fatal("the relay was called")
		}
	})

	t.Run("the instance list narrows the models", func(t *testing.T) {
		narrow := newEnv(t, `{"models":["flux"]}`, models)
		wantToolError(t, narrow.call(t, p, "generate_image", `{"prompt":"a cat","model":"sdxl"}`), "model_not_allowed")
	})

	t.Run("a model listing failure is an upstream failure", func(t *testing.T) {
		bad := newEnv(t, `{}`, &fakeModels{err: errors.New("portal down")})
		if _, err := bad.s.Call(context.Background(), p, bad.srv, "generate_image", json.RawMessage(`{"prompt":"x"}`)); err == nil {
			t.Fatal("want an error")
		}
	})
}

func TestUnknownTool(t *testing.T) {
	e := newEnv(t, `{}`, models)
	wantToolError(t, e.call(t, userPrincipal("a"), "draw", `{}`), "unknown_tool")
}

func parseEdit(t *testing.T, e *env) (fields map[string]string, files map[string]string, bodies map[string][]byte) {
	t.Helper()
	_, params, err := mime.ParseMediaType(e.relay.editType)
	if err != nil {
		t.Fatal(err)
	}
	mr := multipart.NewReader(bytes.NewReader(e.relay.edit), params["boundary"])
	fields, files, bodies = map[string]string{}, map[string]string{}, map[string][]byte{}
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(part)
		if part.FileName() != "" {
			files[part.FormName()] = part.FileName() + "|" + part.Header.Get("Content-Type")
			bodies[part.FormName()] = b
		} else {
			fields[part.FormName()] = string(b)
		}
	}
}

func TestEditImage(t *testing.T) {
	e := newEnv(t, `{}`, models)
	e.s.transform = func(o safefetch.Options) safefetch.Options { return safefetchtest.LoopbackOptions(o, nil) }
	p := userPrincipal("a")

	t.Run("multipart with an image and a mask", func(t *testing.T) {
		res := e.call(t, p, "edit_image", fmt.Sprintf(`{"prompt":"add a hat","image":%q,"mask":%q,"size":"512x512","output_format":"jpeg"}`,
			dataURL("image/png", pngBytes), dataURL("image/png", pngBytes)))
		if res.IsError || len(res.Content) != 3 {
			t.Fatalf("result = %+v", res)
		}
		fields, files, bodies := parseEdit(t, e)
		want := map[string]string{"model": "flux", "prompt": "add a hat", "response_format": "b64_json", "size": "512x512", "output_format": "jpeg"}
		if fmt.Sprint(fields) != fmt.Sprint(want) {
			t.Fatalf("fields = %v, want %v", fields, want)
		}
		if files["image"] != "image.png|image/png" || files["mask"] != "image.png|image/png" || !bytes.Equal(bodies["image"], pngBytes) {
			t.Fatalf("files = %v", files)
		}
	})

	t.Run("a webp source", func(t *testing.T) {
		res := e.call(t, p, "edit_image", fmt.Sprintf(`{"prompt":"x","image":%q}`, dataURL("image/webp", webpBytes)))
		if res.IsError {
			t.Fatalf("result = %+v", res)
		}
		if _, files, _ := parseEdit(t, e); files["image"] != "image.webp|image/webp" {
			t.Fatalf("files = %v", files)
		}
	})

	for name, tc := range map[string]struct{ args, code string }{
		"webp output":      {`{"prompt":"x","image":"%s","output_format":"webp"}`, "invalid_arguments"},
		"no image":         {`{"prompt":"x"}`, "invalid_arguments"},
		"no prompt":        {`{"prompt":"","image":"%s"}`, "invalid_arguments"},
		"gif data url":     {`{"prompt":"x","image":"` + dataURL("image/gif", gifBytes) + `"}`, "invalid_arguments"},
		"label mismatch":   {`{"prompt":"x","image":"` + dataURL("image/png", jpegBytes) + `"}`, "invalid_arguments"},
		"not base64":       {`{"prompt":"x","image":"data:image/png;base64,@@@"}`, "invalid_arguments"},
		"not base64 form":  {`{"prompt":"x","image":"data:image/png,abc"}`, "invalid_arguments"},
		"file path":        {`{"prompt":"x","image":"/etc/passwd"}`, "files.module_disabled"}, // no file backend here
		"file url":         {`{"prompt":"x","image":"file:///etc/passwd"}`, "invalid_arguments"},
		"http url":         {`{"prompt":"x","image":"http://example.com/a.png"}`, "invalid_arguments"},
		"https credential": {`{"prompt":"x","image":"https://u:p@example.com/a.png"}`, "invalid_arguments"},
		"malformed id":     {`{"prompt":"x","image":"img_zz"}`, "image_not_found"},
		"unknown id":       {`{"prompt":"x","image":"img_000000000000000000000000"}`, "image_not_found"},
		"too large":        {`{"prompt":"x","image":"` + dataURL("image/png", append(slices.Clone(pngBytes), make([]byte, 1<<20)...)) + `"}`, "invalid_arguments"},
		"model no edit":    {`{"prompt":"x","image":"%s","model":"sdxl"}`, "edit_not_supported"},
		"model not usable": {`{"prompt":"x","image":"%s","model":"dall-e"}`, "model_not_allowed"},
		"bad mask":         {`{"prompt":"x","image":"%s","mask":"ftp://h/m.png"}`, "invalid_arguments"},
	} {
		t.Run("refuses "+name, func(t *testing.T) {
			args := strings.Replace(tc.args, "%s", dataURL("image/png", pngBytes), 1)
			e.relay.edit = nil
			wantToolError(t, e.call(t, p, "edit_image", args), tc.code)
			if e.relay.edit != nil {
				t.Fatal("the relay was called for a refused call")
			}
		})
	}

	t.Run("a model without edit support when none is named", func(t *testing.T) {
		only := newEnv(t, `{}`, &fakeModels{image: []string{"sdxl"}})
		wantToolError(t, only.call(t, p, "edit_image", fmt.Sprintf(`{"prompt":"x","image":%q}`, dataURL("image/png", pngBytes))), "edit_not_supported")
	})

	t.Run("https source", func(t *testing.T) {
		ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(jpegBytes)
		}))
		defer ts.Close()
		pool := ts.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
		e.s.transform = func(o safefetch.Options) safefetch.Options { return safefetchtest.LoopbackOptions(o, pool) }
		res := e.call(t, p, "edit_image", fmt.Sprintf(`{"prompt":"x","image":%q}`, ts.URL+"/a"))
		if res.IsError {
			t.Fatalf("result = %+v", res)
		}
		_, files, bodies := parseEdit(t, e)
		if files["image"] != "image.jpg|image/jpeg" || !bytes.Equal(bodies["image"], jpegBytes) {
			t.Fatalf("files = %v", files)
		}
	})

	t.Run("https source that is not an image", func(t *testing.T) {
		ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("<html>"))
		}))
		defer ts.Close()
		pool := ts.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
		e.s.transform = func(o safefetch.Options) safefetch.Options { return safefetchtest.LoopbackOptions(o, pool) }
		wantToolError(t, e.call(t, p, "edit_image", fmt.Sprintf(`{"prompt":"x","image":%q}`, ts.URL)), "invalid_arguments")
	})

	t.Run("https source over the cap", func(t *testing.T) {
		ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write(append(slices.Clone(pngBytes), make([]byte, 2<<20)...))
		}))
		defer ts.Close()
		pool := ts.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
		e.s.transform = func(o safefetch.Options) safefetch.Options { return safefetchtest.LoopbackOptions(o, pool) }
		wantToolError(t, e.call(t, p, "edit_image", fmt.Sprintf(`{"prompt":"x","image":%q}`, ts.URL)), "invalid_arguments")
	})
}

// A resolver that answers every name with one address.
type fixedResolver struct{ addr string }

func (r fixedResolver) LookupNetIP(context.Context, string, string) ([]netip.Addr, error) {
	return []netip.Addr{netip.MustParseAddr(r.addr)}, nil
}

func TestEditImageSourceAddressRule(t *testing.T) {
	for name, addr := range map[string]string{
		"private":  "10.0.0.5",
		"loopback": "127.0.0.1",
		"mesh":     "100.64.1.2",
		"own":      "8.8.8.8", // public, but a listener of the gateway
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, `{}`, models)
			e.s.o.Fetch = FetchSource{Resolver: fixedResolver{addr}, DenyAddrs: []netip.Addr{netip.MustParseAddr("8.8.8.8")}}
			res := e.call(t, userPrincipal("a"), "edit_image", `{"prompt":"x","image":"https://img.example.com/a.png"}`)
			wantToolError(t, res, "address_not_public")
			if strings.Contains(text(res), addr) {
				t.Fatalf("the error names the address: %q", text(res))
			}
			if e.relay.edit != nil {
				t.Fatal("the relay was called")
			}
		})
	}
}

func TestImageIDOwnershipAndExpiry(t *testing.T) {
	e := newEnv(t, `{}`, models)
	a, b := userPrincipal("a"), userPrincipal("b")
	gen := func(p mcpgw.Principal) string {
		e.relay.body = okBody("png", pngBytes)
		res := e.call(t, p, "generate_image", `{"prompt":"x"}`)
		m := idsLine.FindStringSubmatch(text(res))
		if m == nil {
			t.Fatalf("no id in %q", text(res))
		}
		return m[1]
	}
	id := gen(a)

	// The blob is stored sealed.
	img, err := e.store.McpImage(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if img.KeyVersion != 1 || bytes.Equal(img.Blob, pngBytes) || img.Principal != "user:a" || img.TokenID != "tok_a" || img.ServerID != "srv_img" || img.MimeType != "image/png" {
		t.Fatalf("stored image = %+v", img)
	}
	if !img.ExpiresAt.Equal(img.CreatedAt.Add(24 * time.Hour)) {
		t.Fatalf("expiry = %v, created %v", img.ExpiresAt, img.CreatedAt)
	}

	edit := func(p mcpgw.Principal, id string) mcpgw.Result {
		return e.call(t, p, "edit_image", fmt.Sprintf(`{"prompt":"x","image":%q}`, id))
	}
	if res := edit(a, id); res.IsError {
		t.Fatalf("own id: %+v", res)
	}
	_, files, bodies := parseEdit(t, e)
	if !bytes.Equal(bodies["image"], pngBytes) || files["image"] != "image.png|image/png" {
		t.Fatalf("the id did not come back as the original bytes: %v", files)
	}

	other, unknown := edit(b, id), edit(a, "img_ffffffffffffffffffffffff")
	wantToolError(t, other, "image_not_found")
	if text(other) != text(unknown) {
		t.Fatalf("another principal's id %q differs from an unknown id %q", text(other), text(unknown))
	}

	// A service with the same raw id is another principal as well.
	svc := mcpgw.Principal{Token: auth.Token{ID: "tok_s", ServiceID: "a", Kind: "service"}}
	wantToolError(t, edit(svc, id), "image_not_found")

	e.clock.advance(24*time.Hour - time.Second)
	if res := edit(a, id); res.IsError {
		t.Fatalf("just before the expiry: %+v", res)
	}
	e.clock.advance(time.Second)
	wantToolError(t, edit(a, id), "image_not_found")
}

func TestImageIDsPerPrincipalAreCapped(t *testing.T) {
	e := newEnv(t, `{}`, models)
	e.relay.body = okBody("png", pngBytes)
	p := userPrincipal("a")
	var first, second string
	for i := 0; i < maxImageIDsPerPrincipal+1; i++ {
		e.clock.advance(time.Second) // a distinct creation time per id
		m := idsLine.FindStringSubmatch(text(e.call(t, p, "generate_image", `{"prompt":"x"}`)))
		if m == nil {
			t.Fatal("no id")
		}
		switch i {
		case 0:
			first = m[1]
		case 1:
			second = m[1]
		}
	}
	wantToolError(t, e.call(t, p, "edit_image", fmt.Sprintf(`{"prompt":"x","image":%q}`, first)), "image_not_found")
	if res := e.call(t, p, "edit_image", fmt.Sprintf(`{"prompt":"x","image":%q}`, second)); res.IsError {
		t.Fatalf("the second id must survive the eviction: %+v", res)
	}
}

func TestImageBackendFailureWording(t *testing.T) {
	e := newEnv(t, `{}`, models)
	p := userPrincipal("a")
	for name, tc := range map[string]struct {
		status int
		body   string
		want   string
	}{
		"envelope code":  {503, `{"error":{"code":"images.upstream_error","message":"x"}}`, "images.upstream_error"},
		"status line":    {503, `<html>`, "upstream status 503 Service Unavailable"},
		"endpoint code":  {400, `{"error":{"code":"images.prompt_required"}}`, "images.prompt_required"},
		"no image":       {200, `{"output_format":"png","data":[]}`, "gateway.chat_run_no_image"},
		"unknown format": {200, `{"output_format":"image/png","data":[{"b64_json":"AAAA"}]}`, "gateway.chat_run_image_format_unknown"},
	} {
		t.Run(name, func(t *testing.T) {
			e.relay.status, e.relay.body = tc.status, tc.body
			res := e.call(t, p, "generate_image", `{"prompt":"x"}`)
			wantToolError(t, res, tc.want)
			if text(res) != tc.want {
				t.Fatalf("text = %q, want %q", text(res), tc.want)
			}
		})
	}
	t.Run("an unreachable gateway", func(t *testing.T) {
		e.relay.err, e.relay.status = errors.New("dial tcp 127.0.0.1:8080: refused"), 0
		if _, err := e.s.Call(context.Background(), p, e.srv, "generate_image", json.RawMessage(`{"prompt":"x"}`)); err == nil {
			t.Fatal("want an upstream failure")
		}
	})
}

type failingStore struct{ Store }

func (failingStore) InsertMcpImage(context.Context, routing.McpImage, int) error {
	return errors.New("disk full")
}

func TestImagesAreReturnedEvenWhenTheIdsCannotBeKept(t *testing.T) {
	e := newEnv(t, `{}`, models)
	e.s.o.Store = failingStore{e.store}
	res := e.call(t, userPrincipal("a"), "generate_image", `{"prompt":"x"}`)
	if res.IsError || len(res.Content) != 3 || !strings.Contains(text(res), "image ids: none") {
		t.Fatalf("result = %+v", res)
	}
}

func TestModelListingIsReadOncePerToolsListAndPerCall(t *testing.T) {
	m := &fakeModels{image: []string{"flux"}, edit: []string{"flux"}}
	e := newEnv(t, `{}`, m)
	if _, err := e.s.Tools(context.Background(), userPrincipal("a"), e.srv); err != nil || m.calls != 1 {
		t.Fatalf("tools/list read the listing %d times (%v)", m.calls, err)
	}
	m.calls = 0
	e.call(t, userPrincipal("a"), "edit_image", fmt.Sprintf(`{"prompt":"x","image":%q}`, dataURL("image/png", pngBytes)))
	if m.calls != 1 {
		t.Fatalf("an edit call read the listing %d times", m.calls)
	}
}

type flakyStore struct {
	Store
	okInserts int
}

func (f *flakyStore) InsertMcpImage(ctx context.Context, img routing.McpImage, limit int) error {
	if f.okInserts == 0 {
		return errors.New("disk full")
	}
	f.okInserts--
	return f.Store.InsertMcpImage(ctx, img, limit)
}

func TestPartialKeepListsEveryStoredId(t *testing.T) {
	e := newEnv(t, `{}`, models)
	e.s.o.Store = &flakyStore{Store: e.store, okInserts: 1}
	e.relay.body = okBody("png", pngBytes, jpegBytes)
	res := e.call(t, userPrincipal("a"), "generate_image", `{"prompt":"x","n":2}`)
	m := regexp.MustCompile(`image ids: (img_[0-9a-f]{24}) \(1 of 2 images could not be kept\)`).FindStringSubmatch(text(res))
	if m == nil || len(res.Content) != 3 {
		t.Fatalf("result = %+v", res)
	}
	if _, err := e.store.McpImage(context.Background(), m[1]); err != nil {
		t.Fatalf("the listed id is not stored: %v", err)
	}
}

func TestEditSourcesShareOneByteBudget(t *testing.T) {
	e := newEnv(t, `{}`, models)
	half := append(slices.Clone(pngBytes), make([]byte, 600<<10)...) // two of these exceed 1 MiB
	img := dataURL("image/png", half)
	wantToolError(t, e.call(t, userPrincipal("a"), "edit_image", fmt.Sprintf(`{"prompt":"x","image":%q,"mask":%q}`, img, img)), "invalid_arguments")
	if e.relay.edit != nil {
		t.Fatal("the relay was called")
	}
	if res := e.call(t, userPrincipal("a"), "edit_image", fmt.Sprintf(`{"prompt":"x","image":%q}`, img)); res.IsError {
		t.Fatalf("one source within the budget: %+v", res)
	}
	// A chat file reference and a file-area path draw on the same budget.
	e.s.o.Files = &fakeFiles{files: map[string]filesrc.File{
		"blob_half":    {Data: half, MimeType: "image/png", Name: "file.png"},
		"/me/half.png": {Data: half, MimeType: "image/png", Name: "half.png"},
	}}
	for _, args := range []string{
		`{"prompt":"x","image":"blob_half","mask":"/me/half.png"}`,
		fmt.Sprintf(`{"prompt":"x","image":%q,"mask":"blob_half"}`, img),
		fmt.Sprintf(`{"prompt":"x","image":"/me/half.png","mask":%q}`, img),
	} {
		e.relay.edit = nil
		wantToolError(t, e.call(t, userPrincipal("a"), "edit_image", args), "invalid_arguments")
		if e.relay.edit != nil {
			t.Fatal("the relay was called")
		}
	}
	if res := e.call(t, userPrincipal("a"), "edit_image", `{"prompt":"x","image":"blob_half"}`); res.IsError {
		t.Fatalf("one file source within the budget: %+v", res)
	}
}

func TestHTTPSSourceRedirectToHTTPIsRefused(t *testing.T) {
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(pngBytes) }))
	defer plain.Close()
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, plain.URL+"/b.png", http.StatusFound)
	}))
	defer ts.Close()
	pool := ts.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	e := newEnv(t, `{}`, models)
	e.s.transform = func(o safefetch.Options) safefetch.Options { return safefetchtest.LoopbackOptions(o, pool) }
	res := e.call(t, userPrincipal("a"), "edit_image", fmt.Sprintf(`{"prompt":"x","image":%q}`, ts.URL))
	wantToolError(t, res, "invalid_url")
	if e.relay.edit != nil {
		t.Fatal("the relay was called")
	}
}

// fakeFiles resolves the refs it holds, as filesrc.Resolver does: a source
// above limit is ErrTooLarge, an unknown ref files.not_found. It records every
// call's ref, limit and chat.
type fakeFiles struct {
	mu       sync.Mutex
	files    map[string]filesrc.File
	errs     map[string]error
	refs     []string
	limits   []int64
	chats    []string
	policies []string
}

func (f *fakeFiles) Resolve(ctx context.Context, _ mcpgw.Principal, policy, ref string, limit int64) (filesrc.File, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refs, f.limits, f.chats = append(f.refs, ref), append(f.limits, limit), append(f.chats, mcpgw.ChatIDFrom(ctx))
	f.policies = append(f.policies, policy)
	if err := f.errs[ref]; err != nil {
		return filesrc.File{}, err
	}
	file, ok := f.files[ref]
	if !ok {
		return filesrc.File{}, files.Refuse("files.not_found", "no such file")
	}
	if int64(len(file.Data)) > limit {
		return filesrc.File{}, filesrc.ErrTooLarge
	}
	return file, nil
}

// fakeSaver records every save and answers from errs by path; a path in
// renamed is saved under its value (a conflict copy).
type fakeSaver struct {
	mu       sync.Mutex
	paths    []string
	files    []filesrc.File
	policies []string
	errs     map[string]error
	renamed  map[string]string
	// access answers AreaAccess; accessPolicies records its policies.
	access         error
	accessPolicies []string
}

func (s *fakeSaver) AreaAccess(_ context.Context, _ mcpgw.Principal, policy string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.accessPolicies = append(s.accessPolicies, policy)
	return s.access
}

func (s *fakeSaver) Save(_ context.Context, _ mcpgw.Principal, policy, path string, f filesrc.File) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.paths, s.files, s.policies = append(s.paths, path), append(s.files, f), append(s.policies, policy)
	if err := s.errs[path]; err != nil {
		return "", err
	}
	if to, ok := s.renamed[path]; ok {
		return to, nil
	}
	return path, nil
}

func TestEditImageFromChatRefAndAreaPath(t *testing.T) {
	e := newEnv(t, `{}`, models)
	ff := &fakeFiles{files: map[string]filesrc.File{
		"blob_photo":      {Data: jpegBytes, MimeType: "image/jpeg", Name: "file.jpg"},
		"/me/masks/m.png": {Data: pngBytes, MimeType: "image/png", Name: "m.png"},
	}}
	e.s.o.Files = ff
	ctx := mcpgw.WithChatID(context.Background(), "chat_1")
	res, err := e.s.Call(ctx, userPrincipal("a"), e.srv, "edit_image", json.RawMessage(`{"prompt":"x","image":" blob_photo ","mask":"/me/masks/m.png"}`))
	if err != nil || res.IsError {
		t.Fatalf("result = %+v, %v", res, err)
	}
	_, parts, bodies := parseEdit(t, e)
	if parts["image"] != "image.jpg|image/jpeg" || !bytes.Equal(bodies["image"], jpegBytes) {
		t.Fatalf("image part = %q", parts["image"])
	}
	if parts["mask"] != "image.png|image/png" || !bytes.Equal(bodies["mask"], pngBytes) {
		t.Fatalf("mask part = %q", parts["mask"])
	}
	if !slices.Equal(ff.refs, []string{"blob_photo", "/me/masks/m.png"}) || !slices.Equal(ff.chats, []string{"chat_1", "chat_1"}) {
		t.Fatalf("resolved %v in chats %v", ff.refs, ff.chats)
	}
	// The mask gets what the image left of the one budget.
	if want := []int64{1 << 20, 1<<20 - int64(len(jpegBytes))}; !slices.Equal(ff.limits, want) {
		t.Fatalf("limits = %v, want %v", ff.limits, want)
	}
}

func TestEditImageRefusesNonImageFile(t *testing.T) {
	e := newEnv(t, `{}`, models)
	e.s.o.Files = &fakeFiles{files: map[string]filesrc.File{
		"blob_doc":    {Data: []byte("%PDF-1.7\n"), MimeType: "application/pdf", Name: "file.pdf"},
		"/me/gif.png": {Data: gifBytes, MimeType: "image/gif", Name: "gif.png"},
		// A label the bytes do not bear out is refused as well.
		"blob_liar": {Data: []byte("%PDF-1.7\n"), MimeType: "image/png", Name: "file.png"},
	}}
	for _, ref := range []string{"blob_doc", "/me/gif.png", "blob_liar"} {
		res := e.call(t, userPrincipal("a"), "edit_image", fmt.Sprintf(`{"prompt":"x","image":%q}`, ref))
		wantToolError(t, res, "invalid_arguments")
		if text(res) != "invalid_arguments: the file is not a png, jpeg or webp image" {
			t.Fatalf("%s: text = %q", ref, text(res))
		}
		if e.relay.edit != nil {
			t.Fatal("the relay was called")
		}
	}
}

func TestEditImageFileSourceRefusals(t *testing.T) {
	big := append(slices.Clone(pngBytes), make([]byte, 1<<20)...)
	ff := &fakeFiles{
		files: map[string]filesrc.File{"/me/big.png": {Data: big, MimeType: "image/png", Name: "big.png"}},
		errs: map[string]error{
			"blob_elsewhere": filesrc.ErrNotInChat,
			"/me/locked.png": files.Refuse("files.read_only", "the area is read-only"),
			"/me/broken.png": errors.New("disk on fire"),
		},
	}
	for name, tc := range map[string]struct{ ref, code, text string }{
		"outside its chat": {"blob_elsewhere", "invalid_arguments", "invalid_arguments: a chat reference only works inside its chat"},
		"not found":        {"/etc/passwd", "files.not_found", "files.not_found: no such file"},
		"files refusal":    {"/me/locked.png", "files.read_only", "files.read_only: the area is read-only"},
		"too large":        {"/me/big.png", "invalid_arguments", "invalid_arguments: the images are larger than the upload limit"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, `{}`, models)
			e.s.o.Files = ff
			res := e.call(t, userPrincipal("a"), "edit_image", fmt.Sprintf(`{"prompt":"x","image":%q}`, tc.ref))
			wantToolError(t, res, tc.code)
			if text(res) != tc.text {
				t.Fatalf("text = %q, want %q", text(res), tc.text)
			}
		})
	}
	t.Run("another failure is an upstream failure", func(t *testing.T) {
		e := newEnv(t, `{}`, models)
		e.s.o.Files = ff
		_, err := e.s.Call(context.Background(), userPrincipal("a"), e.srv, "edit_image", json.RawMessage(`{"prompt":"x","image":"/me/broken.png"}`))
		if err == nil {
			t.Fatal("want an upstream failure")
		}
	})
	t.Run("without a file backend", func(t *testing.T) {
		e := newEnv(t, `{}`, models)
		for _, args := range []string{
			`{"prompt":"x","image":"blob_photo"}`,
			`{"prompt":"x","image":"/me/a.png"}`,
			fmt.Sprintf(`{"prompt":"x","image":%q,"mask":"/me/m.png"}`, dataURL("image/png", pngBytes)),
		} {
			res := e.call(t, userPrincipal("a"), "edit_image", args)
			wantToolError(t, res, "files.module_disabled")
			if e.relay.edit != nil {
				t.Fatal("the relay was called")
			}
		}
	})
	t.Run("anything else names every form", func(t *testing.T) {
		e := newEnv(t, `{}`, models)
		res := e.call(t, userPrincipal("a"), "edit_image", `{"prompt":"x","image":"file:///etc/passwd"}`)
		if text(res) != "invalid_arguments: an image is an image id, a chat file reference, a file-area path, a data: URL or an https URL" {
			t.Fatalf("text = %q", text(res))
		}
	})
}

func TestGenerateSaveToNamesEveryImage(t *testing.T) {
	e := newEnv(t, `{"save_to":"area_rights"}`, models)
	sv := &fakeSaver{}
	e.s.o.Saver = sv
	e.relay.body = okBody("png", pngBytes, jpegBytes)
	res := e.call(t, userPrincipal("a"), "generate_image", `{"prompt":"x","n":2,"save_to":"/me/a.png"}`)
	if res.IsError || len(res.Content) != 3 {
		t.Fatalf("result = %+v", res)
	}
	if !slices.Equal(sv.paths, []string{"/me/a.png", "/me/a-2.png"}) {
		t.Fatalf("saved at %v", sv.paths)
	}
	for i, raw := range [][]byte{pngBytes, jpegBytes} {
		f := sv.files[i]
		if !bytes.Equal(f.Data, raw) || f.MimeType != "image/png" || f.Name != path.Base(sv.paths[i]) || sv.policies[i] != "area_rights" {
			t.Fatalf("save %d = %+v under %q", i, f, sv.policies[i])
		}
	}
	if !strings.HasSuffix(text(res), "\nsaved: /me/a.png, /me/a-2.png") || !idsLine.MatchString(strings.Split(text(res), "\n")[2]) {
		t.Fatalf("text = %q", text(res))
	}
}

func TestSaveToReportsTheWrittenPathAndEachFailure(t *testing.T) {
	e := newEnv(t, `{}`, models)
	sv := &fakeSaver{
		renamed: map[string]string{"/me/x/cat.webp": "/me/x/cat (conflict copy).webp"},
		errs: map[string]error{
			"/me/x/cat-2.webp": files.Refuse("files.exists", "a file exists at the path"),
			"/me/x/cat-3.webp": errors.New("disk on fire"),
		},
	}
	e.s.o.Saver = sv
	e.relay.body = okBody("webp", webpBytes, webpBytes, webpBytes, webpBytes)
	res := e.call(t, userPrincipal("a"), "generate_image", `{"prompt":"x","n":4,"save_to":"/me/x/cat.webp"}`)
	if res.IsError || len(res.Content) != 5 {
		t.Fatalf("result = %+v", res)
	}
	if !slices.Equal(sv.paths, []string{"/me/x/cat.webp", "/me/x/cat-2.webp", "/me/x/cat-3.webp", "/me/x/cat-4.webp"}) {
		t.Fatalf("saved at %v", sv.paths)
	}
	lines := strings.Split(text(res), "\n")
	want := []string{
		"saved: /me/x/cat (conflict copy).webp, /me/x/cat-4.webp",
		"save_error: /me/x/cat-2.webp: files.exists: a file exists at the path",
		"save_error: /me/x/cat-3.webp: save_failed: the image could not be saved",
	}
	if len(lines) != 6 || !slices.Equal(lines[3:], want) {
		t.Fatalf("lines = %q, want %q after the ids", lines, want)
	}
	if strings.Contains(text(res), "fire") {
		t.Fatal("the result names the cause")
	}
}

func TestEditSaveTo(t *testing.T) {
	e := newEnv(t, `{}`, models)
	sv := &fakeSaver{}
	e.s.o.Saver = sv
	e.relay.body = okBody("jpeg", jpegBytes)
	// The key is decoded as mcpgw.SavesFile decodes it: case-insensitively.
	res := e.call(t, userPrincipal("a"), "edit_image", fmt.Sprintf(`{"prompt":"x","image":%q,"SAVE_TO":"/me/out.jpg"}`, dataURL("image/png", pngBytes)))
	if res.IsError || !strings.HasSuffix(text(res), "\nsaved: /me/out.jpg") {
		t.Fatalf("result = %+v", res)
	}
	if len(sv.files) != 1 || sv.files[0].MimeType != "image/jpeg" || !bytes.Equal(sv.files[0].Data, jpegBytes) || sv.policies[0] != "files_rules" {
		t.Fatalf("saves = %+v %v", sv.files, sv.policies)
	}
	if !mcpgw.SavesFile(e.srv, json.RawMessage(`{"SAVE_TO":"/me/out.jpg"}`)) {
		t.Fatal("the approval would not see the save")
	}
}

func TestSaveToIsRefusedBeforeTheRequest(t *testing.T) {
	img := dataURL("image/png", pngBytes)
	for name, tc := range map[string]struct {
		saveTo string
		saver  bool
		code   string
	}{
		"not an area path": {"images/a.png", true, "invalid_arguments"},
		"a URL":            {"https://example.com/a.png", true, "invalid_arguments"},
		"no file name":     {"/me/dir/", true, "invalid_arguments"},
		"a dot name":       {"/me/..", true, "invalid_arguments"},
		"no saver":         {"/me/a.png", false, "files.module_disabled"},
	} {
		for _, tool := range []string{"generate_image", "edit_image"} {
			t.Run(name+" "+tool, func(t *testing.T) {
				e := newEnv(t, `{}`, models)
				if tc.saver {
					e.s.o.Saver = &fakeSaver{}
				}
				args := fmt.Sprintf(`{"prompt":"x","image":%q,"save_to":%q}`, img, tc.saveTo)
				wantToolError(t, e.call(t, userPrincipal("a"), tool, args), tc.code)
				if e.relay.edit != nil || e.relay.generations != 0 {
					t.Fatal("the relay was called")
				}
			})
		}
	}
	t.Run("an empty save_to saves nothing", func(t *testing.T) {
		e := newEnv(t, `{}`, models)
		res := e.call(t, userPrincipal("a"), "generate_image", `{"prompt":"x","save_to":""}`)
		if res.IsError || strings.Contains(text(res), "saved") {
			t.Fatalf("result = %+v", res)
		}
	})
	t.Run("a failed request saves nothing", func(t *testing.T) {
		e := newEnv(t, `{}`, models)
		sv := &fakeSaver{}
		e.s.o.Saver = sv
		e.relay.status, e.relay.body = 503, `<html>`
		wantToolError(t, e.call(t, userPrincipal("a"), "generate_image", `{"prompt":"x","save_to":"/me/a.png"}`), "upstream status 503 Service Unavailable")
		if len(sv.paths) != 0 {
			t.Fatalf("saved %v", sv.paths)
		}
	})
}

// A save the instance's save_to policy cannot write (under the files rules:
// no files grant) is refused before the request, so it bills no generation.
func TestSaveToWithoutFilesGrantIsRefusedBeforeTheRequest(t *testing.T) {
	img := dataURL("image/png", pngBytes)
	for _, tool := range []string{"generate_image", "edit_image"} {
		t.Run(tool, func(t *testing.T) {
			e := newEnv(t, `{}`, models)
			sv := &fakeSaver{access: files.Refuse("files.not_granted", "saving needs access to a files server")}
			e.s.o.Saver = sv
			args := fmt.Sprintf(`{"prompt":"x","image":%q,"save_to":"/me/a.png"}`, img)
			wantToolError(t, e.call(t, userPrincipal("a"), tool, args), "files.not_granted")
			if e.relay.edit != nil || e.relay.generations != 0 || len(sv.paths) != 0 {
				t.Fatal("the relay was called or a save ran")
			}
			if !slices.Equal(sv.accessPolicies, []string{"files_rules"}) {
				t.Fatalf("access asked under %v; want the instance's files rules", sv.accessPolicies)
			}
		})
	}
	t.Run("no save_to asks nothing", func(t *testing.T) {
		e := newEnv(t, `{}`, models)
		sv := &fakeSaver{access: files.Refuse("files.not_granted", "x")}
		e.s.o.Saver = sv
		if res := e.call(t, userPrincipal("a"), "generate_image", `{"prompt":"x"}`); res.IsError || len(sv.accessPolicies) != 0 {
			t.Fatalf("result = %+v, asked %v", res, sv.accessPolicies)
		}
	})
}

// edit_image reads an area path under the instance's save_to policy, which
// governs its file-area access in both directions.
func TestEditImageSourceFollowsSaveToPolicy(t *testing.T) {
	for _, policy := range []string{"files_rules", "area_rights"} {
		e := newEnv(t, `{"save_to":"`+policy+`"}`, models)
		ff := &fakeFiles{files: map[string]filesrc.File{"/me/a.png": {Data: pngBytes, MimeType: "image/png", Name: "a.png"}}}
		e.s.o.Files = ff
		if res := e.call(t, userPrincipal("a"), "edit_image", `{"prompt":"x","image":"/me/a.png","mask":"/me/a.png"}`); res.IsError {
			t.Fatalf("%s: result = %+v", policy, res)
		}
		if !slices.Equal(ff.policies, []string{policy, policy}) {
			t.Fatalf("resolved under %v; want %s for the image and the mask", ff.policies, policy)
		}
	}
}

func TestNumberedPath(t *testing.T) {
	for _, tc := range []struct {
		in   string
		k    int
		want string
	}{
		{"/me/a.png", 1, "/me/a.png"},
		{"/me/a.png", 2, "/me/a-2.png"},
		{"/me/a", 3, "/me/a-3"},
		{"/me/a.tar.gz", 2, "/me/a.tar-2.gz"},
		{"/me/.hidden", 2, "/me/.hidden-2"},
		{"/team/x/b.c/pic.jpeg", 4, "/team/x/b.c/pic-4.jpeg"},
	} {
		if got := numberedPath(tc.in, tc.k); got != tc.want {
			t.Errorf("numberedPath(%q, %d) = %q, want %q", tc.in, tc.k, got, tc.want)
		}
	}
}

func TestSchemasOfferSaveToAndFileSources(t *testing.T) {
	for _, edit := range []bool{false, true} {
		var sch struct {
			Properties map[string]struct {
				Description string `json:"description"`
			} `json:"properties"`
		}
		if err := json.Unmarshal(schemaOf(edit, nil), &sch); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(sch.Properties["save_to"].Description, "never overwritten") {
			t.Fatalf("edit=%v save_to = %+v", edit, sch.Properties["save_to"])
		}
		if edit && !strings.Contains(sch.Properties["image"].Description, "blob_") {
			t.Fatalf("image = %+v", sch.Properties["image"])
		}
	}
	if strings.Contains(editDescription, "file paths are not accepted") {
		t.Fatalf("description = %q", editDescription)
	}
}
