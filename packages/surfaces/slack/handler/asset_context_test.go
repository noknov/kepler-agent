package slackhandler

import (
	"context"
	"testing"

	slackclient "github.com/noknov/kepler-agent/packages/surfaces/slack/client"
	slackgateway "github.com/noknov/kepler-agent/packages/surfaces/slack/gateway"
	slackhome "github.com/noknov/kepler-agent/packages/surfaces/slack/home"
	"github.com/noknov/kepler-agent/packages/userprefs"
)

type cancelAfterAssetWrite struct {
	userprefs.Store
	cancel context.CancelFunc
}

func (s cancelAfterAssetWrite) DeleteAsset(context.Context, string, userprefs.AssetKind, string) error {
	s.cancel()
	return nil
}
func (s cancelAfterAssetWrite) SetAssetActive(context.Context, string, userprefs.AssetKind, string, bool) error {
	s.cancel()
	return nil
}
func (s cancelAfterAssetWrite) UpsertAsset(_ context.Context, asset userprefs.Asset) (userprefs.Asset, error) {
	s.cancel()
	return asset, nil
}
func (s cancelAfterAssetWrite) ListAllAssets(context.Context, string, userprefs.AssetKind) ([]userprefs.Asset, error) {
	return nil, nil
}

type assetHomePublisher struct{ calls int }

func (p *assetHomePublisher) PublishHome(context.Context, string, map[string]any) error {
	p.calls++
	return nil
}

func TestAssetChangesDoNotRefreshHomeAfterCancellation(t *testing.T) {
	for _, action := range []string{"activate", "delete", "upload"} {
		t.Run(action, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			publisher := &assetHomePublisher{}
			h := Handler{UserPrefs: cancelAfterAssetWrite{cancel: cancel}, Slack: &slackclient.Client{}, Home: slackhome.Controller{Slack: publisher}}
			interaction := slackgateway.Interaction{UserID: "U1"}
			switch action {
			case "activate":
				h.setAssetActive(ctx, interaction, "rule:one", true)
			case "delete":
				h.deleteAsset(ctx, interaction, "rule:one")
			case "upload":
				interaction.View.CallbackID = rulesCallbackID
				interaction.View.State = map[string]map[string]slackgateway.InteractionValue{
					"asset_content": {"asset_content": {Value: "hello"}},
					"asset_name":    {"asset_name": {Value: "style"}},
				}
				h.handleViewSubmission(ctx, interaction)
			}
			if ctx.Err() == nil {
				t.Fatal("test did not reach the asset write")
			}
			if publisher.calls != 0 {
				t.Fatalf("published %d homes after cancellation", publisher.calls)
			}
		})
	}
}
