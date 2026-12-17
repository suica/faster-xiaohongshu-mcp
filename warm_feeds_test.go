package main

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

func TestResolveFeedMode(t *testing.T) {
	cases := []struct {
		name        string
		requested   string
		warmEnabled bool
		want        string
		wantErr     bool
	}{
		{"default_warm_on", "", true, feedModeFast, false},
		{"default_warm_off", "", false, feedModeCold, false},
		{"explicit_fast", "fast", false, feedModeFast, false},
		{"explicit_top_upper", " TOP ", false, feedModeTop, false},
		{"explicit_cold", "cold", true, feedModeCold, false},
		{"invalid", "turbo", true, "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveFeedMode(tc.requested, tc.warmEnabled)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestParseWarmFeedsPayload(t *testing.T) {
	raw := `{
		"ok": true,
		"url": "https://www.xiaohongshu.com/explore",
		"feeds": [
			{"id": "n1", "xsecToken": "t1", "modelType": "note", "noteCard": {"displayTitle": "ICLR 2027"}},
			{"id": "l1", "xsecToken": "", "modelType": "live_v2", "noteCard": {}}
		]
	}`
	feeds, err := parseWarmFeedsPayload(raw)
	require.NoError(t, err)
	require.Len(t, feeds, 1)
	require.Equal(t, "n1", feeds[0].ID)
	require.Equal(t, "ICLR 2027", feeds[0].NoteCard.DisplayTitle)

	_, err = parseWarmFeedsPayload(`{"ok":false,"error":"RISK_OR_AUTH","url":"https://www.xiaohongshu.com/website-login/captcha"}`)
	require.True(t, errors.Is(err, errWarmFeedRiskOrAuth))

	_, err = parseWarmFeedsPayload(`{"ok":false,"error":"NO_FEED_STORE","url":"https://www.xiaohongshu.com/explore"}`)
	require.Error(t, err)
	require.False(t, errors.Is(err, errWarmFeedRiskOrAuth))
}

func TestListFeedsSchema(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	ctx := context.Background()
	server := InitMCPServer(&AppServer{})
	clientTransport, serverTransport := mcp.NewInMemoryTransports()
	serverSession, err := server.Connect(ctx, serverTransport, nil)
	require.NoError(t, err)
	t.Cleanup(func() { serverSession.Close() })
	client := mcp.NewClient(&mcp.Implementation{Name: "schema-test", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, clientTransport, nil)
	require.NoError(t, err)
	t.Cleanup(func() { session.Close() })

	tools, err := session.ListTools(ctx, nil)
	require.NoError(t, err)
	var schema jsonschema.Schema
	found := false
	for _, tool := range tools.Tools {
		if tool.Name == "list_feeds" {
			found = true
			encoded, err := json.Marshal(tool.InputSchema)
			require.NoError(t, err)
			require.NoError(t, json.Unmarshal(encoded, &schema))
		}
	}
	require.True(t, found)
	require.Contains(t, schema.Properties, "mode")
	resolved, err := schema.Resolve(nil)
	require.NoError(t, err)

	for _, raw := range []string{`{}`, `{"mode":"fast"}`, `{"mode":"top"}`, `{"mode":"cold"}`} {
		var input any
		require.NoError(t, json.Unmarshal([]byte(raw), &input))
		require.NoError(t, resolved.Validate(input))
	}
}
