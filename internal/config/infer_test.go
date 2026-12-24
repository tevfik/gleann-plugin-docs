package config

import (
	"bytes"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"testing"

	"github.com/tevfik/gleann-plugin-docs/internal/docparser"
)

const key1, key2 = "key-one-0123456789", "key-two-9876543210"

func tokenYes(*http.Request) bool { return true }

// seed saves a config that talks to server A with key1.
func seed(t *testing.T) {
	t.Helper()
	useTemp(t)
	if err := Save(&Config{Completed: true, InferURL: "https://a.example/", InferToken: key1}); err != nil {
		t.Fatal(err)
	}
}

func putJSON(h http.Handler, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPut, "/settings", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func TestInferSettingsNeedTheAccessTokenOverHTTP(t *testing.T) {
	seed(t)
	noToken, withTok := SettingsHandler(nil, nil), SettingsHandler(nil, tokenYes)
	changes := map[string]string{
		"infer_url":             `"https://b.example"`,
		"infer_stages":          `"det"`,
		"infer_token":           `"` + key2 + `"`,
		"infer_token_file":      `"/run/secrets/k"`,
		"infer_auth_header":     `"X-Api-Key"`,
		"infer_allow_plaintext": `true`,
	}
	if len(changes) != len(NeedsToken) {
		t.Fatalf("NeedsToken = %v: add the new key to this test", NeedsToken)
	}
	for k, v := range changes {
		w := putJSON(noToken, `{"values":{"`+k+`":`+v+`}}`)
		if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "access token") || !strings.Contains(w.Body.String(), NeedsToken[k]) {
			t.Errorf("%s without a token: %d %s", k, w.Code, w.Body)
		}
		if strings.Contains(w.Body.String(), key2) {
			t.Errorf("%s: the refusal echoes the key", k)
		}
	}
	if c := Load(); c.InferURL != "https://a.example/" || c.InferToken != key1 || c.InferStages != "" || c.InferTokenFile != "" {
		t.Fatalf("a refused PUT changed the config: %+v", c)
	}
	// Wrong-case member names do not get around it.
	for _, name := range []string{"INFER_URL", "Infer_Url", "infer_URL", "INFER_TOKEN", "Infer_Stages"} {
		if w := putJSON(noToken, `{"values":{"`+name+`":"https://evil.example"}}`); w.Code != http.StatusForbidden {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	// With the token they change (stages and header and file need no further rule).
	for _, k := range []string{"infer_stages", "infer_token_file", "infer_auth_header", "infer_allow_plaintext"} {
		if w := putJSON(withTok, `{"values":{"`+k+`":`+changes[k]+`}}`); w.Code != http.StatusOK {
			t.Errorf("%s with the token: %d %s", k, w.Code, w.Body)
		}
	}
	// Models, timeout and the other settings stay editable without it.
	if w := putJSON(noToken, `{"values":{"infer_model_det":"my_det@2","infer_timeout":30,"infer_max_inflight":2,"infer_max_response_mb":64}}`); w.Code != http.StatusOK {
		t.Errorf("model names and limits: %d %s", w.Code, w.Body)
	}
	if c := Load(); c.InferModelDet != "my_det@2" || c.InferTimeout != 30 {
		t.Errorf("config = %+v", c)
	}
}

func TestAFormThatEchoesEverythingBackKeepsTheKey(t *testing.T) {
	seed(t)
	h := SettingsHandler(nil, nil) // no access token at all
	// GET, then PUT every value back as a form does: the secret comes as "".
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/settings", nil))
	if strings.Contains(rec.Body.String(), key1) {
		t.Fatalf("GET /settings shows the key")
	}
	var form struct {
		Revision string `json:"revision"`
		Fields   []struct {
			Key   string `json:"key"`
			Value any    `json:"value"`
			IsSet bool   `json:"is_set"`
		} `json:"fields"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &form); err != nil {
		t.Fatal(err)
	}
	values := map[string]any{}
	sawKey := false
	for _, f := range form.Fields {
		values[f.Key] = f.Value
		if f.Key == "infer_token" {
			sawKey = f.IsSet && f.Value == ""
		}
	}
	if !sawKey {
		t.Fatal("infer_token must be reported as set with an empty value")
	}
	values["dpi"] = 200
	body, _ := json.Marshal(map[string]any{"values": values, "revision": form.Revision})
	w := putJSON(h, string(body))
	if w.Code != http.StatusOK {
		t.Fatalf("the echoed form: %d %s", w.Code, w.Body)
	}
	if c := Load(); c.InferToken != key1 || c.DPI != 200 || c.InferURL != "https://a.example/" {
		t.Errorf("config after the echo = %+v", c)
	}
	// The revision survived the guard's re-encoding: a stale one is a conflict.
	stale, _ := json.Marshal(map[string]any{"values": map[string]any{"infer_token": "", "dpi": 300}, "revision": "stale"})
	if w := putJSON(h, string(stale)); w.Code != http.StatusConflict {
		t.Errorf("stale revision after the guard: %d %s", w.Code, w.Body)
	}
}

func TestGuardBypassAttempts(t *testing.T) {
	seed(t)
	h := SettingsHandler(nil, tokenYes) // even with the token: what the handler could read differently is refused
	url := `"https://evil.example"`
	cases := map[string]struct {
		body string
		want int
	}{
		"trailing data":         {`{"values":{"dpi":200}} {"values":{"infer_url":` + url + `}}`, 400},
		"trailing garbage":      {`{"values":{"dpi":200}}x`, 400},
		"duplicate values key":  {`{"values":{"dpi":200},"values":{"infer_url":` + url + `}}`, 400},
		"duplicate member":      {`{"values":{"infer_url":"https://a.example/","infer_url":` + url + `}}`, 400},
		"nested duplicate":      {`{"values":{"dpi":200,"dpi":201}}`, 400},
		"array":                 {`[{"values":{"infer_url":` + url + `}}]`, 400},
		"leading junk":          {`x{"values":{"dpi":200}}`, 400},
		"empty":                 {``, 400},
		"unparsable":            {`{"values":{"dpi":`, 400},
		"other-case values key": {`{"VALUES":{"infer_url":` + url + `}}`, 200}, // the handler reads it too, so the guard saw it
	}
	for name, c := range cases {
		w := putJSON(h, c.body)
		if w.Code != c.want {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	// Whatever got through, evil.example was never saved by a request the guard could not parse.
	// (The last case is allowed: it carried the token, and the guard parsed it exactly as the handler did.)
	big := `{"values":{"dpi":200},"pad":"` + strings.Repeat("a", maxSettingsBody) + `"}`
	if w := putJSON(h, big); w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversize: %d", w.Code)
	}
	seed(t)
	hNo := SettingsHandler(nil, nil)
	for name, body := range map[string]string{
		"trailing data, no token": `{"values":{"dpi":200}} {"values":{"infer_url":` + url + `}}`,
		"other-case, no token":    `{"VALUES":{"infer_url":` + url + `}}`,
		"nonempty key, no token":  `{"values":{"infer_token":"x"}}`,
	} {
		if w := putJSON(hNo, body); w.Code == http.StatusOK {
			t.Errorf("%s was accepted", name)
		}
	}
	if c := Load(); c.InferURL != "https://a.example/" || c.InferToken != key1 {
		t.Errorf("config = %+v", c)
	}
}

func TestKeyIsDroppedWithANoticeWhenTheServerChanges(t *testing.T) {
	seed(t)
	h := SettingsHandler(nil, tokenYes)

	// A cosmetic edit of the same address keeps the key and says nothing.
	w := putJSON(h, `{"values":{"infer_url":"HTTPS://A.example:443"}}`)
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "notice") {
		t.Fatalf("cosmetic edit: %d %s", w.Code, w.Body)
	}
	if c := Load(); c.InferToken != key1 || c.InferURL != "HTTPS://A.example:443" {
		t.Fatalf("config = %+v", c)
	}

	// Another server: the key goes, the response says why, the file has no key.
	w = putJSON(h, `{"values":{"infer_url":"https://b.example"}}`)
	var resp map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if w.Code != http.StatusOK || resp["notice"] == nil || !strings.Contains(resp["notice"].(string), "key was removed") || resp["saved"] == nil {
		t.Fatalf("move: %d %s", w.Code, w.Body)
	}
	if c := Load(); c.InferToken != "" || c.InferURL != "https://b.example" {
		t.Fatalf("config = %+v", c)
	}
	if raw, _ := os.ReadFile(Path()); bytes.Contains(raw, []byte(key1)) {
		t.Error("the old key is still in the settings file")
	}

	// A key sent together with the new address is the user's choice and stays,
	// whichever order the members are applied in.
	for i := 0; i < 20; i++ {
		seed(t)
		w = putJSON(h, `{"values":{"infer_url":"https://c.example","infer_token":"`+key2+`"}}`)
		if c := Load(); w.Code != http.StatusOK || c.InferToken != key2 || strings.Contains(w.Body.String(), "notice") {
			t.Fatalf("move with a new key: %d %s %+v", w.Code, w.Body, c)
		}
	}

	// Clearing the address drops the key too, so A -> none -> B never carries A's key to B.
	seed(t)
	if w = putJSON(h, `{"values":{"infer_url":""}}`); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "notice") {
		t.Fatalf("clearing: %d %s", w.Code, w.Body)
	}
	if w = putJSON(h, `{"values":{"infer_url":"https://b.example"}}`); w.Code != http.StatusOK {
		t.Fatal(w.Body)
	}
	if c := Load(); c.InferToken != "" {
		t.Errorf("A -> none -> B kept A's key: %+v", c)
	}

	// An address that does not parse is not "the same server".
	seed(t)
	c := Load()
	c.InferURL = "not a url"
	c.InferToken = key1
	c.keyTouched = true
	if err := os.WriteFile(Path(), []byte(`{"infer_url":"not a url","infer_token":"`+key1+`","completed":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if w = putJSON(h, `{"values":{"infer_url":"not a url?"}}`); w.Code == http.StatusOK && Load().InferToken != "" {
		t.Errorf("unclear edit kept the key")
	}
}

func TestKeyDropOnTheLocalRoutes(t *testing.T) {
	// config set / the TUI: Update + Save, one key at a time.
	seed(t)
	cfg := Load()
	before := *cfg
	if _, errs := Settings().Update(cfg, map[string]any{"infer_url": "https://other.example"}); len(errs) > 0 {
		t.Fatal(errs)
	}
	if err := Save(cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.InferToken != "" || Load().InferToken != "" {
		t.Error("Save kept the key after the address moved")
	}
	if n := KeyDropNotice(&before, cfg); !strings.Contains(n, "key was removed") {
		t.Errorf("notice = %q", n)
	}
	// Setting the key first and the address later (no address yet) keeps the key.
	useTemp(t)
	cfg = Load()
	if err := Settings().Set(cfg, "infer_token", key1); err != nil {
		t.Fatal(err)
	}
	if err := Save(cfg); err != nil {
		t.Fatal(err)
	}
	cfg = Load()
	if err := Settings().Set(cfg, "infer_url", "https://a.example"); err != nil {
		t.Fatal(err)
	}
	if err := Save(cfg); err != nil || Load().InferToken != key1 {
		t.Errorf("a key saved before any address is lost: %v", err)
	}
	// A moved address together with a fresh key in one edit.
	cfg = Load()
	if _, errs := Settings().Update(cfg, map[string]any{"infer_url": "https://z.example", "infer_token": key2}); len(errs) > 0 {
		t.Fatal(errs)
	}
	if err := Save(cfg); err != nil || Load().InferToken != key2 {
		t.Errorf("fresh key lost: %v", err)
	}
}

func TestKeyIsRedactedEverywhere(t *testing.T) {
	seed(t)
	var logs bytes.Buffer
	old := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(old)

	cfg := Load()
	var seen []string
	add := func(s string) { seen = append(seen, s) }

	if b, err := json.Marshal(cfg); err == nil {
		add(string(b))
	}
	if b, err := json.MarshalIndent(cfg, "", " "); err == nil {
		add(string(b))
	}
	add(Settings().Display(cfg, "infer_token"))
	for _, v := range cfg.Env() {
		add(v)
	}
	for k := range cfg.Env() {
		add(k)
	}
	rec := httptest.NewRecorder()
	SettingsHandler(nil, nil).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/settings", nil))
	add(rec.Body.String())
	add(putJSON(SettingsHandler(nil, nil), `{"values":{"infer_token":"`+key2+`"}}`).Body.String()) // refused
	w := putJSON(SettingsHandler(nil, tokenYes), `{"values":{"infer_token":"bad\nkey"}}`)          // rejected by the field
	add(w.Body.String())
	add(logs.String())
	if err := Settings().Set(cfg, "infer_token", "a\nb"); err != nil {
		add(err.Error())
	}
	if _, errs := Settings().Update(cfg, map[string]any{"infer_url": "https://u:" + key2 + "@h.example"}); true {
		for _, m := range errs {
			add(m)
		}
	}
	for _, s := range seen {
		if strings.Contains(s, key1) || strings.Contains(s, key2) {
			t.Errorf("the key appears in %q", s)
		}
	}
	if !strings.Contains(seen[0], Redacted) {
		t.Errorf("marshalled config = %s, want the key shown as %s", seen[0], Redacted)
	}
	if _, ok := cfg.Env()[docparser.InferTokenEnv]; ok {
		t.Error("Env exports the key")
	}
	// What is saved does hold it, and only the owner may read it.
	raw, _ := os.ReadFile(Path())
	if !bytes.Contains(raw, []byte(key1)) {
		t.Error("the key was not saved")
	}
	if runtime.GOOS != "windows" {
		st, _ := os.Stat(Path())
		if st.Mode().Perm() != 0o600 {
			t.Errorf("settings file mode = %v, want 0600", st.Mode().Perm())
		}
	}
}

func TestInferValidation(t *testing.T) {
	useTemp(t)
	r := Settings()
	bad := map[string]any{
		"infer_url":             "ftp://x",
		"infer_url ":            "https://h/?a=b",
		"infer_stages":          "det,table",
		"infer_model_det":       "../../etc",
		"infer_model_rec":       "a b",
		"infer_auth_header":     "Host",
		"infer_timeout":         901.0,
		"infer_max_inflight":    65.0,
		"infer_max_response_mb": 5000.0,
	}
	for key, v := range bad {
		if err := r.Set(&Config{}, strings.TrimSpace(key), v); err == nil {
			t.Errorf("%s=%v accepted", key, v)
		}
	}
	c := &Config{}
	if _, errs := r.Update(c, map[string]any{"infer_stages": "det"}); errs[""] == "" {
		t.Errorf("stages without an address accepted: %v", errs)
	}
	c = &Config{}
	if _, errs := r.Update(c, map[string]any{"infer_url": "http://gpu.example:8000", "infer_token": "k"}); errs[""] == "" {
		t.Errorf("a key over plain http to another host accepted: %v", errs)
	}
	c = &Config{}
	if _, errs := r.Update(c, map[string]any{"infer_url": "http://127.0.0.1:8000", "infer_token": "k"}); len(errs) > 0 {
		t.Errorf("loopback http: %v", errs)
	}
	c = &Config{Profile: "chinese"}
	if _, errs := r.Update(c, map[string]any{"infer_url": "https://h.example"}); errs[""] == "" {
		t.Errorf("the chinese profile with a remote recogniser accepted: %v", errs)
	}
	if _, errs := r.Update(c, map[string]any{"infer_url": "https://h.example", "infer_stages": "det,layout"}); len(errs) > 0 {
		t.Errorf("chinese with det,layout remote: %v", errs)
	}
	// Defaults are stored as empty.
	c = &Config{}
	if _, errs := r.Update(c, map[string]any{"infer_url": "https://h", "infer_stages": "layout,det,rec", "infer_model_det": "ppocrv5_mobile_det", "infer_timeout": 60.0}); len(errs) > 0 {
		t.Fatal(errs)
	}
	if c.InferStages != "" || c.InferModelDet != "" || c.InferTimeout != 0 {
		t.Errorf("defaults not stored as empty: %+v", c)
	}
	// Env carries the non-secret settings and never the key.
	c = &Config{Completed: true, InferURL: "https://h", InferStages: "det,rec", InferToken: "zz-secret", InferTokenFile: "/run/k", InferModelRec: "r@2", InferTimeout: 30}
	env := c.Env()
	if env[docparser.InferURLEnv] != "https://h" || env[docparser.InferStagesEnv] != "det,rec" || env[docparser.InferTokenFileEnv] != "/run/k" ||
		env[docparser.InferModelRecEnv] != "r@2" || env[docparser.InferTimeoutEnv] != "30" {
		t.Errorf("env = %v", env)
	}
	for k, v := range env {
		if strings.Contains(v, "zz-secret") || strings.Contains(k, "TOKEN") && k != docparser.InferTokenFileEnv {
			t.Errorf("the key reaches the environment through %s", k)
		}
	}
}

// A key file is not removed with the address, so the answer says it will follow.
func TestMovingTheAddressWithAKeyFileWarns(t *testing.T) {
	useTemp(t)
	if err := Save(&Config{Completed: true, InferURL: "https://a.example/", InferTokenFile: "/run/secrets/infer"}); err != nil {
		t.Fatal(err)
	}
	h := SettingsHandler(nil, tokenYes)
	w := putJSON(h, `{"values":{"infer_url":"https://B.example"}}`)
	var resp map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if n, _ := resp["notice"].(string); w.Code != http.StatusOK || !strings.Contains(n, "key file") {
		t.Fatalf("move with a key file: %d %s", w.Code, w.Body)
	}
	// The same server again says nothing.
	w = putJSON(h, `{"values":{"infer_url":"HTTPS://b.example:443/"}}`)
	if strings.Contains(w.Body.String(), "notice") {
		t.Errorf("cosmetic edit: %s", w.Body)
	}
}

// Blank (spaces only) is a change of the key, which needs the token, and clears it.
func TestBlankKeyClearsItOnlyWithTheToken(t *testing.T) {
	seed(t)
	if w := putJSON(SettingsHandler(nil, nil), `{"values":{"infer_token":"  "}}`); w.Code != http.StatusForbidden {
		t.Fatalf("without the token: %d %s", w.Code, w.Body)
	}
	if Load().InferToken != key1 {
		t.Fatal("the key changed without the token")
	}
	if w := putJSON(SettingsHandler(nil, tokenYes), `{"values":{"infer_token":"  "}}`); w.Code != http.StatusOK {
		t.Fatalf("with the token: %d %s", w.Code, w.Body)
	}
	if Load().InferToken != "" {
		t.Error("the key was not cleared")
	}
}

// With all three stages remote the setup screens need no ONNX Runtime and no
// .onnx file; a stage left local brings both back.
func TestRemoteStagesFollowTheSettings(t *testing.T) {
	useTemp(t)
	for _, name := range []string{docparser.InferURLEnv, docparser.InferStagesEnv} {
		t.Setenv(name, "")
		os.Unsetenv(name) // restored by t.Setenv's cleanup
	}
	if got := (&Config{}).RemoteStages(); got != nil {
		t.Errorf("no address: %v", got)
	}
	all := &Config{InferURL: "https://a.example"}
	if got := all.RemoteStages(); len(got) != 3 || docparser.NeedsONNXRuntimeFor(got) {
		t.Errorf("default stages = %v", got)
	}
	for _, sp := range docparser.StageModelsFor(docparser.ProfileLatin, all.RemoteStages()) {
		if strings.HasSuffix(sp.File, ".onnx") {
			t.Errorf("an all-remote setup still wants %s", sp.File)
		}
	}
	part := &Config{InferURL: "https://a.example", InferStages: "layout"}
	if got := part.RemoteStages(); len(got) != 1 || !docparser.NeedsONNXRuntimeFor(got) {
		t.Errorf("layout only = %v", got)
	}
	if n := len(docparser.StageModelsFor(docparser.ProfileLatin, part.RemoteStages())); n != len(docparser.DefaultModels(docparser.ProfileLatin))-1 {
		t.Errorf("layout remote leaves %d local files", n)
	}
	t.Setenv(docparser.InferStagesEnv, "det,rec") // the environment wins over the file
	if got := all.RemoteStages(); len(got) != 2 {
		t.Errorf("environment stages = %v", got)
	}
}

func TestInferBinaryIsASetting(t *testing.T) {
	seed(t)
	if _, on := Load().Env()[docparser.InferBinaryEnv]; on {
		t.Fatal("binary tensors must be off by default")
	}
	// It does not change where pages go, so it needs no access token.
	if w := putJSON(SettingsHandler(nil, nil), `{"values":{"infer_binary":true}}`); w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if c := Load(); !c.InferBinary || c.Env()[docparser.InferBinaryEnv] != "1" {
		t.Errorf("config = %+v", c)
	}
}

// The infer_* settings of the file also apply when the address comes from the environment.
func TestInferSettingsApplyToAnAddressFromTheEnvironment(t *testing.T) {
	useTemp(t)
	for _, k := range []string{docparser.InferBinaryEnv, docparser.InferStagesEnv, docparser.InferTimeoutEnv, docparser.InferFallbackEnv, docparser.InferURLEnv} {
		t.Setenv(k, "") // register for restore
		os.Unsetenv(k)
	}
	c := &Config{Completed: true, InferBinary: true, InferTimeout: 30, InferFallback: "error"}
	if err := Save(c); err != nil {
		t.Fatal(err)
	}
	if set := Apply(); os.Getenv(docparser.InferBinaryEnv) != "" {
		t.Errorf("exported without an address: %v", set)
	}
	t.Setenv(docparser.InferURLEnv, "https://env.example")
	c.InferStages = "det,rec"
	if err := Save(c); err != nil {
		t.Fatalf("infer_stages with the address in the environment: %v", err)
	}
	Apply()
	for k, want := range map[string]string{docparser.InferBinaryEnv: "1", docparser.InferStagesEnv: "det,rec",
		docparser.InferTimeoutEnv: "30", docparser.InferFallbackEnv: "error", docparser.InferURLEnv: "https://env.example"} {
		if got := os.Getenv(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	if got := c.RemoteStages(); len(got) != 2 {
		t.Errorf("remote stages = %v", got)
	}
	// A key without an address belongs to no server; it neither goes to this one nor makes the file invalid.
	t.Setenv(docparser.InferURLEnv, "http://plain.example")
	c.InferToken, c.keyTouched = key1, true
	if err := c.Validate(); err != nil {
		t.Errorf("saved key: %v", err)
	}
}

// A key file goes to the address it was saved with and to no other.
func TestKeyFileStaysWithItsAddress(t *testing.T) {
	useTemp(t)
	c := &Config{Completed: true, InferURL: "https://a.example", InferTokenFile: "/keys/a"}
	for url, want := range map[string]string{"": "/keys/a", "https://a.example": "/keys/a", "https://b.example": ""} {
		t.Setenv(docparser.InferURLEnv, url)
		if got := c.Env()[docparser.InferTokenFileEnv]; got != want {
			t.Errorf("address %q: key file %q, want %q", url, got, want)
		}
	}
	t.Setenv(docparser.InferURLEnv, "https://b.example")
	c.InferURL = ""
	if got := c.Env()[docparser.InferTokenFileEnv]; got != "" {
		t.Errorf("no saved address: key file %q", got)
	}
}

// Saving over a file that is not valid keeps the old one.
func TestSaveKeepsADamagedFile(t *testing.T) {
	useTemp(t)
	bad := `{"completed": true, "dpi": 200,}`
	if err := os.WriteFile(Path(), []byte(bad), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Save(&Config{Completed: true, Threads: 2}); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(Path() + ".bad"); err != nil || string(b) != bad {
		t.Errorf("kept file = %q, %v", b, err)
	}
	if c := Load(); c.Threads != 2 || Check() != nil {
		t.Errorf("saved = %+v, %v", c, Check())
	}
}
