package gosdk

import (
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/oddin-gg/gosdk/types"
)

func TestNewConfig_Defaults(t *testing.T) {
	cfg := NewConfig("token", types.IntegrationEnvironment)

	if cfg.AccessToken() != "token" {
		t.Errorf("token: got %q", cfg.AccessToken())
	}
	if cfg.Environment() != types.IntegrationEnvironment {
		t.Errorf("env: got %v", cfg.Environment())
	}
	if cfg.DefaultLocale() != types.EnLocale {
		t.Errorf("default locale: got %q", cfg.DefaultLocale())
	}
	if cfg.MaxInactivity() != defaultMaxInactivity {
		t.Errorf("max inactivity: got %v", cfg.MaxInactivity())
	}
	if cfg.MaxRecoveryExecution() != defaultMaxRecoveryExecution {
		t.Errorf("max recovery: got %v", cfg.MaxRecoveryExecution())
	}
	if cfg.SdkNodeID() != nil {
		t.Errorf("sdkNodeID should be nil by default")
	}
	if cfg.Region() != types.RegionDefault {
		t.Errorf("region: got %q", cfg.Region())
	}
	if cfg.Logger() != nil {
		t.Errorf("logger should be nil by default")
	}
	// Opt-OUT polarity: a zero value would strip names from every consumer.
	if !cfg.MessageNameResolution() {
		t.Errorf("message name resolution should default to true")
	}
	if !cfg.MatchRosterProfiles() {
		t.Errorf("match roster profiles should default to true")
	}
}

func TestMatchFixture_DefaultAndOption(t *testing.T) {
	if !NewConfig("token", types.IntegrationEnvironment).MatchFixture() {
		t.Errorf("match fixture should default to true")
	}
	cfg := NewConfig("token", types.IntegrationEnvironment, WithMatchFixture(false))
	if cfg.MatchFixture() {
		t.Errorf("WithMatchFixture(false): got true")
	}
	if got := cfg.String(); !strings.Contains(got, "matchFixture:false") {
		t.Errorf("Config.String() = %q, want matchFixture:false", got)
	}
	if got := NewConfig("token", types.IntegrationEnvironment).String(); !strings.Contains(got, "matchFixture:true") {
		t.Errorf("Config.String() = %q, want matchFixture:true", got)
	}
}

func TestWithMatchRosterProfiles(t *testing.T) {
	cfg := NewConfig("token", types.IntegrationEnvironment, WithMatchRosterProfiles(false))
	if cfg.MatchRosterProfiles() {
		t.Errorf("WithMatchRosterProfiles(false): got true")
	}
	if got := cfg.String(); !strings.Contains(got, "rosterProfiles:false") {
		t.Errorf("Config.String() = %q, want rosterProfiles:false", got)
	}
}

func TestWithMessageNameResolution(t *testing.T) {
	cfg := NewConfig("token", types.IntegrationEnvironment, WithMessageNameResolution(false))
	if cfg.MessageNameResolution() {
		t.Errorf("WithMessageNameResolution(false): got true")
	}
	if !NewConfig("token", types.IntegrationEnvironment, WithMessageNameResolution(true)).MessageNameResolution() {
		t.Errorf("WithMessageNameResolution(true): got false")
	}
}

// TestConfig_String_ReportsMessageNames pins the messageNames field of
// Config.String to its positional argument: a startup log of the config
// is the first place an operator looks when names come back None.
func TestConfig_String_ReportsMessageNames(t *testing.T) {
	if got := NewConfig("token", types.IntegrationEnvironment).String(); !strings.Contains(got, "messageNames:true") {
		t.Errorf("default Config.String() = %q, want messageNames:true", got)
	}
	got := NewConfig("token", types.IntegrationEnvironment, WithMessageNameResolution(false)).String()
	if !strings.Contains(got, "messageNames:false") {
		t.Errorf("opted-out Config.String() = %q, want messageNames:false", got)
	}
}

func TestNewConfig_AllOptions(t *testing.T) {
	logger := slog.Default()
	cfg := NewConfig("tok", types.TestEnvironment,
		WithNodeID(42),
		WithDefaultLocale(types.RuLocale),
		WithPreloadLocales(types.EnLocale, types.DeLocale),
		WithRegion(types.APSouthEast1),
		WithAPIHost("api.example.test"),
		WithMQHost("mq.example.test"),
		WithMessagingPort(5673),
		WithExchangeName("custom_exchange"),
		WithReplayExchangeName("custom_replay"),
		WithSportIDPrefix("sr:sport:"),
		WithMaxInactivity(45*time.Second),
		WithMaxRecoveryExecution(2*time.Hour),
		WithInitialSnapshotTime(15*time.Minute),
		WithHTTPClientTimeout(45*time.Second),
		WithExceptionStrategy(StrategyThrow),
		WithLogger(logger),
		WithExtendedDataReporting(true),
		WithAPICallLogging(APILogResponses),
		WithAPICallBodyLimit(128*1024),
		WithAMQPPrefetch(2000),
		WithSubscriptionBuffer(512),
	)

	if got := cfg.SdkNodeID(); got == nil || *got != 42 {
		t.Errorf("nodeID: got %v", got)
	}
	if cfg.DefaultLocale() != types.RuLocale {
		t.Errorf("default locale: got %q", cfg.DefaultLocale())
	}
	preload := cfg.PreloadLocales()
	if len(preload) != 2 || preload[0] != types.EnLocale || preload[1] != types.DeLocale {
		t.Errorf("preload locales: got %v", preload)
	}
	if cfg.Region() != types.APSouthEast1 {
		t.Errorf("region: got %q", cfg.Region())
	}
	if cfg.MaxInactivity() != 45*time.Second {
		t.Errorf("max inactivity: got %v", cfg.MaxInactivity())
	}
	if cfg.MaxRecoveryExecution() != 2*time.Hour {
		t.Errorf("max recovery: got %v", cfg.MaxRecoveryExecution())
	}
	if cfg.Logger() != logger {
		t.Errorf("logger: not propagated")
	}
}

// TestConfig_PreloadLocales_ReturnsCopy verifies that callers can't mutate
// the config's internal locale slice through the returned slice header.
func TestConfig_PreloadLocales_ReturnsCopy(t *testing.T) {
	cfg := NewConfig("t", types.TestEnvironment,
		WithPreloadLocales(types.EnLocale, types.RuLocale),
	)
	preload := cfg.PreloadLocales()
	preload[0] = types.DeLocale // mutate the returned copy
	again := cfg.PreloadLocales()
	if again[0] != types.EnLocale {
		t.Fatalf("internal slice was mutated through returned copy: got %v", again)
	}
}

// TestConfig_NodeID_ReturnsCopy verifies the internal *int isn't aliased.
func TestConfig_NodeID_ReturnsCopy(t *testing.T) {
	cfg := NewConfig("t", types.TestEnvironment, WithNodeID(7))
	id := cfg.SdkNodeID()
	if id == nil || *id != 7 {
		t.Fatalf("got %v", id)
	}
	*id = 99 // mutate through returned pointer
	again := cfg.SdkNodeID()
	if again == nil || *again != 7 {
		t.Fatalf("internal nodeID was mutated through returned pointer: got %v", again)
	}
}

// TestNewConfig_OptionOrderApplies confirms later options override earlier
// ones (consistent with the functional-options idiom).
func TestNewConfig_OptionOrderApplies(t *testing.T) {
	cfg := NewConfig("t", types.TestEnvironment,
		WithMaxInactivity(10*time.Second),
		WithMaxInactivity(99*time.Second),
	)
	if cfg.MaxInactivity() != 99*time.Second {
		t.Fatalf("got %v, want 99s (last option wins)", cfg.MaxInactivity())
	}
}
