package decision

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDecide(t *testing.T) {
	key := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(key, []byte("sk-test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	message := func(stop, text string) string {
		data, _ := json.Marshal(map[string]any{
			"id": "msg_1", "type": "message", "role": "assistant", "model": "m", "stop_reason": stop,
			"content": []any{map[string]any{"type": "thinking", "thinking": "", "signature": "s"}, map[string]any{"type": "text", "text": text}},
			"usage":   map[string]any{"input_tokens": 1, "output_tokens": 1},
		})
		return string(data)
	}
	for name, c := range map[string]struct {
		status int
		body   string
		want   Answer
		err    string
	}{
		"approve":  {200, message("end_turn", `{"decision":"approve","reason":"fine"}`), Answer{Approve, "fine"}, ""},
		"ask":      {200, message("end_turn", `{"decision":"ask","reason":"unsure"}`), Answer{Ask, "unsure"}, ""},
		"unknown":  {200, message("end_turn", `{"decision":"yes","reason":""}`), Answer{}, `answered "yes"`},
		"no json":  {200, message("end_turn", `approve`), Answer{}, "the model's answer"},
		"refusal":  {200, message("refusal", `{"decision":"approve","reason":""}`), Answer{}, `stopped with "refusal"`},
		"cut off":  {200, message("max_tokens", `{"decision":"approve","reason":""}`), Answer{}, `stopped with "max_tokens"`},
		"rejected": {401, `{"type":"error","error":{"type":"authentication_error","message":"bad key"}}`, Answer{}, "bad key"},
	} {
		t.Run(name, func(t *testing.T) {
			var got struct {
				Model    string
				System   []struct{ Text string }
				Messages []struct{ Content []struct{ Text string } }
				Output   struct {
					Format struct {
						Type   string
						Schema map[string]any
					}
				} `json:"output_config"`
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/messages" || r.Header.Get("Authorization") != "Bearer sk-test" {
					t.Errorf("%s with %q", r.URL.Path, r.Header.Get("Authorization"))
				}
				if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
					t.Error(err)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(c.status)
				io.WriteString(w, c.body)
			}))
			defer srv.Close()
			t.Setenv("ANTHROPIC_BASE_URL", srv.URL)
			ans, err := Anthropic{KeyFile: key}.Decide(t.Context(), "m", "only a.com", map[string]string{"box": "web"})
			if ans != c.want || (err == nil) != (c.err == "") || err != nil && !strings.Contains(err.Error(), c.err) {
				t.Errorf("%+v, %v", ans, err)
			}
			if got.Model != "m" || len(got.System) != 1 || !strings.HasSuffix(got.System[0].Text, "\n\nonly a.com") || got.Messages[0].Content[0].Text != `{"box":"web"}` || got.Output.Format.Type != "json_schema" || got.Output.Format.Schema == nil {
				t.Errorf("asked %+v", got)
			}
		})
	}
	if _, err := (Anthropic{KeyFile: key + "x"}).Decide(t.Context(), "m", "", nil); err == nil {
		t.Error("decided without a key")
	}
}
