package deviceprofiles

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestProfilesResolutionAndFiltering(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "device-profiles.json")
	raw := `{
  "defaultProfile": "victor",
  "profiles": {
    "victor": {
      "name": "Victor",
      "fullName": "Victor Huang",
      "gbrainSlug": "people/victor-huang",
      "devices": ["dev-victor"]
    },
    "anna": {
      "name": "Anna",
      "fullName": "Dr. Anna Huang",
      "gbrainSlug": "people/anna-huang",
      "devices": ["dev-anna"],
      "remoteIps": ["100.82.105.34", "192.168.1.92"],
      "allowedThreadIds": ["th-anna-1"],
      "allowedTitlePrefixes": ["Anna "],
      "allowedBotSlugs": ["astrid", "freud"]
    }
  }
}`
	if err := os.WriteFile(cfgPath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ALMA_DEVICE_PROFILES", cfgPath)

	// Anna's device resolves to Anna and filters threads & bots.
	reqAnna := httptest.NewRequest(http.MethodGet, "/api/threads", nil)
	reqAnna.Header.Set(DeviceHeader, "dev-anna")
	anna := ForRequest(reqAnna)
	if anna == nil || anna.Name != "Anna" {
		t.Fatalf("expected Anna profile, got %#v", anna)
	}
	if !anna.AllowsThread("th-anna-1", "Random Title") {
		t.Fatal("expected allowedThreadId match")
	}
	if !anna.AllowsThread("th-new", "Anna Jarvis") {
		t.Fatal("expected allowedTitlePrefix match")
	}
	if anna.AllowsThread("th-victor", "Spark") {
		t.Fatal("expected Victor thread to be hidden from Anna")
	}
	if !anna.AllowsBotSlug("astrid") || !anna.AllowsBotSlug("Freud") || anna.AllowsBotSlug("spark") {
		t.Fatal("unexpected bot slug filtering for Anna")
	}
	// Anna's Desktop Remote Access resolves via X-Alma-Remote-IP.
	reqAnnaMac := httptest.NewRequest(http.MethodGet, "/api/threads", nil)
	reqAnnaMac.Header.Set(RemoteIPHeader, "100.82.105.34")
	if got := ForRequest(reqAnnaMac); got == nil || got.Name != "Anna" || !got.HasThreadFilter() {
		t.Fatalf("expected Anna profile via RemoteIP, got %#v", got)
	}
	if got := anna.RoomLabel(); got != "Anna (Dr. Anna Huang, people/anna-huang)" {
		t.Fatalf("unexpected room label: %q", got)
	}

	// Victor's device (and desktop with no header) resolves to Victor with no filter.
	reqDesktop := httptest.NewRequest(http.MethodGet, "/api/threads", nil)
	vic := ForRequest(reqDesktop)
	if vic == nil || vic.Name != "Victor" || vic.HasThreadFilter() || vic.HasBotFilter() {
		t.Fatalf("expected unfiltered Victor default profile, got %#v", vic)
	}
	if !vic.AllowsThread("th-victor", "Spark") || !vic.AllowsThread("th-anna-1", "Anna Freud") {
		t.Fatal("expected Victor to see all threads")
	}

	// Frame injection enriches userMessageMetadata.senderProfile + ephemeralContext.
	frame := []byte(`{"type":"generate_response","data":{"threadId":"th-anna-1","userMessage":{"role":"user","parts":[{"type":"text","text":"hi astrid"}]}}}`)
	out := InjectFrameSender(frame, anna, "dev-anna")
	var parsed map[string]any
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatal(err)
	}
	data := parsed["data"].(map[string]any)
	md := data["userMessageMetadata"].(map[string]any)
	sp := md["senderProfile"].(map[string]any)
	if sp["name"] != "Anna" || sp["gbrainSlug"] != "people/anna-huang" || sp["deviceId"] != "dev-anna" {
		t.Fatalf("unexpected senderProfile: %#v", sp)
	}
	eph, _ := data["ephemeralContext"].(string)
	if !strings.Contains(eph, "[Current speaker: Anna (Dr. Anna Huang, people/anna-huang)]") {
		t.Fatalf("unexpected ephemeralContext: %q", eph)
	}

	// Cron/automated frames are untouched.
	cronFrame := []byte(`{"type":"generate_response","data":{"threadId":"th-1","source":"cron"}}`)
	if got := string(InjectFrameSender(cronFrame, anna, "dev-anna")); got != string(cronFrame) {
		t.Fatalf("expected cron frame unchanged, got %s", got)
	}
}
