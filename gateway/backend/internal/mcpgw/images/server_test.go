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
	"op-ai-gateway/internal/routing"
	"op-ai-gateway/internal/safefetch"
	"op-ai-gateway/internal/safefetch/safefetchtest"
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
		"file path":        {`{"prompt":"x","image":"/etc/passwd"}`, "invalid_arguments"},
		"file url":         {`{"prompt":"x","image":"file:///etc/passwd"}`, "invalid_arguments"},
		"http url":         {`{"prompt":"x","image":"http://example.com/a.png"}`, "invalid_arguments"},
		"https credential": {`{"prompt":"x","image":"https://u:p@example.com/a.png"}`, "invalid_arguments"},
		"malformed id":     {`{"prompt":"x","image":"img_zz"}`, "image_not_found"},
		"unknown id":       {`{"prompt":"x","image":"img_000000000000000000000000"}`, "image_not_found"},
		"too large":        {`{"prompt":"x","image":"` + dataURL("image/png", append(slices.Clone(pngBytes), make([]byte, 1<<20)...)) + `"}`, "invalid_arguments"},
		"model no edit":    {`{"prompt":"x","image":"%s","model":"sdxl"}`, "edit_not_supported"},
		"model not usable": {`{"prompt":"x","image":"%s","model":"dall-e"}`, "model_not_allowed"},
		"bad mask":         {`{"prompt":"x","image":"%s","mask":"/tmp/m.png"}`, "invalid_arguments"},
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
