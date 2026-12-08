package control

import (
	"testing"

	"github.com/one-vs/freehand-go/internal/config"
)

func TestModelsScopeAndServiceText(t *testing.T) {
	t.Setenv("FREEHAND_HOME", t.TempDir())
	t.Setenv("OPENAI_API_KEY", "")
	for _, c := range []struct{ cfg, scope, service string }{
		{`{"provider":"openai-responses","api_base":"https://api.openai.com/v1","api_key_env":"OPENAI_API_KEY"}`,
			"0dcbf44101c5bbe403d3fa33662e705766069f45d52d719378707112db2cd0d0", "OpenAI API"},
		{`{"provider":"openai-chat","api_base":"http://localhost:11434/v1","auth":"none","connection_id":"abc"}`,
			"efebd98f97bafb10ab6bebadc1c8788bf4ac6a8e540b5db3b6b739a1935d124e", "localhost:11434"},
		{`{"provider":"anthropic","api_base":"https://api.anthropic.com","api_key_env":"ANTHROPIC_API_KEY"}`,
			"2e68c75c87ce99ac80757fa484f8eb6e3a1ed5900db6d69a34088b78ec542b4c", "Anthropic API"},
		{`{"provider":"openai-chat","gateway":{"api_base":"https://gw.example/v1","api_key_env":"GW","z":1.0,"a":"é"}}`,
			"558a4182c1b77e2c110e404449a4b860c8822fd341677b5032f221edf2ee89b3", "No service set"},
	} {
		d, err := config.ParseDoc([]byte(c.cfg))
		if err != nil {
			t.Fatal(err)
		}
		if got := ModelsScope(d); got != c.scope {
			t.Errorf("ModelsScope(%s) = %s, want %s", c.cfg, got, c.scope)
		}
		if got := ServiceText(d, ""); got != c.service {
			t.Errorf("ServiceText(%s) = %q, want %q", c.cfg, got, c.service)
		}
	}
}
