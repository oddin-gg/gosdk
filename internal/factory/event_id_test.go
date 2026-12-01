package factory

import (
	"crypto/tls"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/oddin-gg/gosdk/internal/api"
	feedXML "github.com/oddin-gg/gosdk/internal/feed/xml"
	log "github.com/oddin-gg/gosdk/internal/log"
	"github.com/oddin-gg/gosdk/internal/producer"
	"github.com/oddin-gg/gosdk/types"
)

func TestBuildMessage_EventIDSurvivesFailedEventBuild(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/descriptions/producers") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/xml")
		_, _ = io.WriteString(w, `<producers response_code="OK"><producer id="1" name="live" active="true" scope="live"/></producers>`)
	}))
	defer srv.Close()

	apiClient := api.New(minimalCfg{})
	apiClient.SetHTTPClient(&http.Client{
		Transport: &rewriteHTTPClient{
			target: srv.URL,
			base:   &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}},
		},
		Timeout: 2 * time.Second,
	})
	producers := producer.NewManager(minimalCfg{}, apiClient, log.New(nil))
	if err := producers.Open(t.Context()); err != nil {
		t.Fatalf("open producers: %v", err)
	}
	f := NewFeedMessageFactory(newEntityFactory(t, srv), nil, producers, minimalCfg{}, log.New(nil), nil)
	eventID := types.URN{Prefix: "od", Type: "match", ID: 42}
	tests := []struct {
		name    string
		message types.BasicMessage
	}{
		{"odds_change", &feedXML.OddsChange{ProductID: 1}},
		{"bet_stop", &feedXML.BetStop{MessageAttributes: feedXML.MessageAttributes{Product: 1}}},
		{"bet_settlement", &feedXML.BetSettlement{ProductID: 1}},
		{"bet_cancel", &feedXML.BetCancel{MessageAttributes: feedXML.MessageAttributes{Product: 1}}},
		{"fixture_change", &feedXML.FixtureChange{ProductID: 1}},
		{"rollback_bet_settlement", &feedXML.RollbackBetSettlement{MessageAttributes: feedXML.MessageAttributes{Product: 1}}},
		{"rollback_bet_cancel", &feedXML.RollbackBetCancel{MessageAttributes: feedXML.MessageAttributes{Product: 1}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			msg := &types.FeedMessage{
				BasicFeedMessage: types.BasicFeedMessage{
					RoutingKey: &types.RoutingKeyInfo{
						FullRoutingKey: "lo.-.-." + tt.name + ".od:sport:1.od:match:42.-",
						SportID:        &types.URN{Prefix: "od", Type: "sport", ID: 1},
						EventID:        &eventID,
					},
					RawMessage: []byte("<" + tt.name + "/>"),
				},
				Message: tt.message,
			}

			out, err := f.BuildMessage(t.Context(), msg)
			if err != nil {
				t.Fatalf("BuildMessage: %v", err)
			}
			withEvent, ok := out.(interface {
				types.WithEvent
				types.WithEventID
			})
			if !ok {
				t.Fatalf("BuildMessage returned %T without Event/EventID", out)
			}
			if withEvent.Event() != nil {
				t.Fatalf("Event() = %v, want nil after a failed match build", withEvent.Event())
			}
			if got := withEvent.EventID(); got != eventID {
				t.Errorf("EventID() = %v, want %v", got, eventID)
			}
		})
	}
}
