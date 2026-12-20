package portal

import (
	"context"
	"encoding/json"
	"op-ai-gateway/internal/mcpconf"
	"op-ai-gateway/internal/routing"
	"reflect"
	"testing"
	"time"
)

func TestImageModelWarnings(t *testing.T) {
	listing := []ModelDTO{
		{ID: "sd", Image: true, ImageEdit: true},
		{ID: "flux", Image: true, ImageEdit: false},
		{ID: "chat", Image: false},
		{ID: "img-group", Image: true, ImageEdit: true, IsGroup: true},
	}
	w := func(code, model string) McpServerWarning { return McpServerWarning{Code: code, Model: model} }
	cases := []struct {
		name    string
		set     mcpconf.ImagesSettings
		listing []ModelDTO
		want    []McpServerWarning
	}{
		{"all fine", mcpconf.ImagesSettings{Models: []string{"sd", "img-group"}, DefaultModel: "sd"}, listing, nil},
		{
			"unknown and not image",
			mcpconf.ImagesSettings{Models: []string{"sd", "typo", "chat"}},
			listing,
			[]McpServerWarning{w(McpWarnImageModelUnknown, "typo"), w(McpWarnImageModelNotImage, "chat")},
		},
		{
			"default without edit, no list",
			mcpconf.ImagesSettings{DefaultModel: "flux"},
			listing,
			[]McpServerWarning{w(McpWarnDefaultModelNoEdit, "flux")},
		},
		{
			"default without edit, in list",
			mcpconf.ImagesSettings{Models: []string{"flux"}, DefaultModel: "flux"},
			listing,
			[]McpServerWarning{w(McpWarnDefaultModelNoEdit, "flux")},
		},
		{
			"unknown default",
			mcpconf.ImagesSettings{DefaultModel: "vendor/x"},
			listing,
			[]McpServerWarning{w(McpWarnImageModelUnknown, "vendor/x")},
		},
		{
			"not image once",
			mcpconf.ImagesSettings{Models: []string{"chat"}, DefaultModel: "chat"},
			listing,
			[]McpServerWarning{w(McpWarnImageModelNotImage, "chat")},
		},
		{"empty listing", mcpconf.ImagesSettings{Models: []string{"typo"}, DefaultModel: "typo"}, nil, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := imageModelWarnings(tc.set, tc.listing); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestMcpImageServerSaveReturnsWarnings(t *testing.T) {
	m := newMcpFixture(t)
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	ctx := context.Background()
	rs := m.e.svc.routes
	for _, err := range []error{
		rs.CreateAIServer(ctx, routing.AIServer{ID: "srv_t", Name: "t", Domain: "t.test", Status: routing.ServerStatusActive, HealthStatus: routing.HealthHealthy, CreatedAt: now, UpdatedAt: now}),
		rs.CreateApplication(ctx, routing.Application{ID: "app_t", ServerID: "srv_t", Type: routing.ProviderVLLM, Port: 8000, Scheme: "https", APIFlavors: imageServingFlavors, Status: routing.ServerStatusActive, CreatedAt: now, UpdatedAt: now}),
		rs.CreateMapping(ctx, routing.ModelMapping{ID: "map_t", ApplicationID: "app_t", GatewayModelName: "text-model", AppModelName: "text-model", Status: routing.ServerStatusActive, CreatedAt: now, UpdatedAt: now}),
	} {
		if err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	if got := m.s.ManageModels(ctx, m.f.owner).Data; len(got) == 0 {
		t.Fatal("fixture listing is empty")
	}

	srv := m.create(t, "pics", mcpconf.KindImages, json.RawMessage(`{"models":["no-such-model"]}`))
	want := []McpServerWarning{{Code: McpWarnImageModelUnknown, Model: "no-such-model"}}
	if !reflect.DeepEqual(srv.Warnings, want) {
		t.Fatalf("create warnings = %+v, want %+v", srv.Warnings, want)
	}

	upd, err := m.s.UpdateMcpServer(ctx, m.f.owner, srv.ID, McpServerRequest{Settings: json.RawMessage(`{"models":[]}`)})
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if upd.Warnings != nil {
		t.Fatalf("update warnings = %+v, want none", upd.Warnings)
	}
	upd, err = m.s.UpdateMcpServer(ctx, m.f.owner, srv.ID, McpServerRequest{Settings: json.RawMessage(`{"models":["no-such-model"]}`)})
	if err != nil || len(upd.Warnings) != 1 {
		t.Fatalf("update warnings = %+v, err %v", upd.Warnings, err)
	}

	upd, err = m.s.UpdateMcpServer(ctx, m.f.owner, srv.ID, McpServerRequest{Settings: json.RawMessage(`{"models":[" no-such-model ","no-such-model"]}`)})
	if err != nil || !reflect.DeepEqual(upd.Warnings, want) {
		t.Fatalf("whitespace-variant update warnings = %+v, want %+v, err %v", upd.Warnings, want, err)
	}

	if web := m.create(t, "search", mcpconf.KindWebSearch, webSettings("")); web.Warnings != nil {
		t.Fatalf("web search warnings = %+v", web.Warnings)
	}
	got, err := m.s.GetMcpServer(ctx, m.f.owner, srv.ID)
	if err != nil || got.Warnings != nil {
		t.Fatalf("get warnings = %+v, err %v", got.Warnings, err)
	}
	list, err := m.s.ListMcpServers(ctx, m.f.owner)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range list {
		if d.Warnings != nil {
			t.Fatalf("list warnings on %s = %+v", d.Slug, d.Warnings)
		}
	}
}
