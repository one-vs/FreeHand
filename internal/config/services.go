package config

import (
	"fmt"
	"os"
	"regexp"
	"strings"
)

// Provider names: the API a session talks to and the native format of its transcript.
const (
	ProviderResponses = "openai-responses"
	ProviderAnthropic = "anthropic"
	ProviderChat      = "openai-chat"
	ProviderCopilot   = "copilot"
)

// ProviderDefaults are the address and key variable a provider uses when a config names neither.
type ProviderDefaults struct {
	APIBase   string
	APIKeyEnv string
}

var providerDefaults = map[string]ProviderDefaults{
	ProviderResponses: {"https://api.openai.com/v1", "OPENAI_API_KEY"},
	ProviderChat:      {"", "OPENAI_API_KEY"},
	ProviderAnthropic: {"https://api.anthropic.com", "ANTHROPIC_API_KEY"},
	ProviderCopilot:   {"https://api.githubcopilot.com", "COPILOT_GITHUB_TOKEN"},
}

// DefaultsOf returns the defaults of provider name; an unknown name gets the
// Responses defaults.
func DefaultsOf(name string) ProviderDefaults {
	if d, ok := providerDefaults[name]; ok {
		return d
	}
	return providerDefaults[ProviderResponses]
}

// Service is a built-in preset for signing in to a known service.
type Service struct {
	ID        string
	Label     string
	Provider  string
	APIKeyEnv string
	// APIBase may leave places open, such as "{region}", filled in at sign-in.
	APIBase string
	// Region is the region offered first when APIBase has a {region} place.
	Region string
	Model  string
	// Auth is the sign-in mode when it is not an API key ("google").
	Auth string
	// Deployment marks services that name a model by the deployment the person made of it.
	Deployment bool
}

// Services lists the built-in presets in the order they are offered.
var Services = []Service{
	{ID: "openai", Label: "OpenAI", Provider: ProviderResponses, APIKeyEnv: "OPENAI_API_KEY"},
	{ID: "anthropic", Label: "Anthropic", Provider: ProviderAnthropic, APIKeyEnv: "ANTHROPIC_API_KEY"},
	{ID: "openrouter", Label: "OpenRouter", Provider: ProviderChat, APIKeyEnv: "OPENROUTER_API_KEY",
		APIBase: "https://openrouter.ai/api/v1", Model: "anthropic/claude-opus-5.5"},
	{ID: "gemini", Label: "Google Gemini", Provider: ProviderChat, APIKeyEnv: "GEMINI_API_KEY",
		APIBase: "https://generativelanguage.googleapis.com/v1beta/openai", Model: "gemini-4-neon"},
	{ID: "deepseek", Label: "DeepSeek", Provider: ProviderChat, APIKeyEnv: "DEEPSEEK_API_KEY",
		APIBase: "https://api.deepseek.com/v1", Model: "deepseek-v4-pro"},
	{ID: "kimi", Label: "Moonshot Kimi", Provider: ProviderChat, APIKeyEnv: "MOONSHOT_API_KEY",
		APIBase: "https://api.moonshot.ai/v1", Model: "kimi-k3.1-pro"},
	{ID: "kimi-cn", Label: "Moonshot Kimi (CN)", Provider: ProviderChat, APIKeyEnv: "MOONSHOT_API_KEY",
		APIBase: "https://api.moonshot.cn/v1", Model: "kimi-k3.1-pro"},
	{ID: "qwen", Label: "Alibaba Qwen", Provider: ProviderChat, APIKeyEnv: "DASHSCOPE_API_KEY",
		APIBase: "https://dashscope-intl.aliyuncs.com/compatible-mode/v1", Model: "qwen3.8-max"},
	{ID: "qwen-cn", Label: "Alibaba Qwen (CN)", Provider: ProviderChat, APIKeyEnv: "DASHSCOPE_API_KEY",
		APIBase: "https://dashscope.aliyuncs.com/compatible-mode/v1", Model: "qwen3.8-max"},
	{ID: "zai", Label: "Z.ai GLM", Provider: ProviderChat, APIKeyEnv: "ZAI_API_KEY",
		APIBase: "https://api.z.ai/api/paas/v4", Model: "glm-5.3"},
	{ID: "zhipu", Label: "Zhipu GLM (CN)", Provider: ProviderChat, APIKeyEnv: "ZHIPU_API_KEY",
		APIBase: "https://open.bigmodel.cn/api/paas/v4", Model: "glm-5.3"},
	{ID: "minimax", Label: "MiniMax", Provider: ProviderChat, APIKeyEnv: "MINIMAX_API_KEY",
		APIBase: "https://api.minimax.io/v1", Model: "MiniMax-M3"},
	{ID: "minimax-cn", Label: "MiniMax (CN)", Provider: ProviderChat, APIKeyEnv: "MINIMAX_API_KEY",
		APIBase: "https://api.minimax.cn/v1", Model: "MiniMax-M3"},
	{ID: "xai", Label: "xAI", Provider: ProviderChat, APIKeyEnv: "XAI_API_KEY",
		APIBase: "https://api.x.ai/v1", Model: "grok-4.7"},
	{ID: "groq", Label: "Groq", Provider: ProviderChat, APIKeyEnv: "GROQ_API_KEY",
		APIBase: "https://api.groq.com/openai/v1", Model: "openai/gpt-oss-120b"},
	{ID: "mistral", Label: "Mistral", Provider: ProviderChat, APIKeyEnv: "MISTRAL_API_KEY",
		APIBase: "https://api.mistral.ai/v1", Model: "mistral-large-4"},
	// A Bedrock key has no model listing, and the models an account may call depend
	// on its region, so the model is only a starting point.
	{ID: "bedrock", Label: "Amazon Bedrock", Provider: ProviderAnthropic, APIKeyEnv: "AWS_BEARER_TOKEN_BEDROCK",
		APIBase: "https://bedrock-runtime.{region}.amazonaws.com/anthropic", Region: "us-east-1",
		Model: "global.anthropic.claude-opus-5-5"},
	{ID: "bedrock-openai", Label: "Bedrock (OpenAI API)", Provider: ProviderChat, APIKeyEnv: "AWS_BEARER_TOKEN_BEDROCK",
		APIBase: "https://bedrock-runtime.{region}.amazonaws.com/openai/v1", Region: "us-east-1",
		Model: "openai.gpt-oss-120b-1:0"},
	// Azure names a model by its deployment; the preset's model is the name offered first.
	{ID: "azure", Label: "Azure OpenAI", Provider: ProviderResponses, APIKeyEnv: "AZURE_OPENAI_API_KEY",
		APIBase: "https://{resource}.openai.azure.com/openai/v1", Model: "gpt-6.1-sol", Deployment: true},
	{ID: "azure-claude", Label: "Azure Foundry Claude", Provider: ProviderAnthropic, APIKeyEnv: "ANTHROPIC_FOUNDRY_API_KEY",
		APIBase: "https://{resource}.services.ai.azure.com/anthropic", Model: "claude-opus-5-5", Deployment: true},
	// Vertex AI signs requests with the person's Google Cloud sign-in in their project.
	{ID: "vertex", Label: "Google Vertex AI", Provider: ProviderChat, Auth: "google",
		APIBase: "https://aiplatform.googleapis.com/v1/projects/{project}/locations/global/endpoints/openapi",
		Model:   "google/gemini-4-neon"},
	{ID: "vertex-claude", Label: "Vertex AI Claude", Provider: ProviderAnthropic, Auth: "google",
		APIBase: "https://aiplatform.googleapis.com/v1/projects/{project}/locations/global",
		Model:   "claude-opus-5-5"},
}

// ServiceByID returns the preset with the given id.
func ServiceByID(id string) (Service, bool) {
	for _, s := range Services {
		if s.ID == id {
			return s, true
		}
	}
	return Service{}, false
}

// Place is a part of a preset's address left open, with the pattern a value must
// match (so that no value can move the address to another host) and a description.
type Place struct {
	Name    string
	Pattern string
	What    string
	re      *regexp.Regexp
}

// Match reports whether value fills the place in full.
func (p Place) Match(value string) bool { return p.re.MatchString(value) }

func place(name, pattern, what string) Place {
	return Place{name, pattern, what, regexp.MustCompile(`^(?:` + pattern + `)$`)}
}

// Places are the open parts a preset address may have.
var Places = map[string]Place{
	"region":   place("region", `[a-z]{2}(?:-[a-z]+)+-\d{1,2}`, "a region name like us-east-1"),
	"resource": place("resource", `[a-z0-9](?:[a-z0-9-]{0,62}[a-z0-9])?`, "a resource name like my-resource"),
	"project":  place("project", `[a-z][a-z0-9-]{4,28}[a-z0-9]`, "a Google Cloud project ID like my-project"),
}

var placeRef = regexp.MustCompile(`\{(\w+)\}`)

// placeEnv lists the environment variables the vendors' own tools read for a place.
var placeEnv = map[string][]string{
	"region":  {"AWS_REGION", "AWS_DEFAULT_REGION"},
	"project": {"GOOGLE_CLOUD_PROJECT", "CLOUDSDK_CORE_PROJECT", "GCLOUD_PROJECT"},
}

// PlaceValue is an open place of a preset address and the value offered first.
type PlaceValue struct {
	Name  string
	Value string
}

// ServicePlaces returns the places id's address leaves open, in address order, each
// with the value offered first: a valid value from the environment, else the
// preset's, else "" (a resource name only the person knows).
func ServicePlaces(id string) []PlaceValue {
	s, _ := ServiceByID(id)
	var out []PlaceValue
	for _, m := range placeRef.FindAllStringSubmatch(s.APIBase, -1) {
		name := m[1]
		value := ""
		for _, env := range placeEnv[name] {
			v := strings.TrimSpace(os.Getenv(env))
			if p, ok := Places[name]; ok && p.Match(v) {
				value = v
				break
			}
		}
		if value == "" && name == "region" {
			value = s.Region
		}
		out = append(out, PlaceValue{name, value})
	}
	return out
}

// PlaceProblem describes what is wrong with value for a place, or "" when nothing is.
func PlaceProblem(name, value string) string {
	p := Places[name]
	if value == "" {
		return "Enter " + p.What + "."
	}
	if p.re == nil || p.Match(value) {
		return ""
	}
	return fmt.Sprintf("%s is not %s.", pyQuote(value), p.What)
}

// pyQuote quotes s the way error messages show a value: in single quotes, or in
// double quotes when s contains a single quote and no double quote.
func pyQuote(s string) string {
	q := "'"
	if strings.Contains(s, "'") && !strings.Contains(s, `"`) {
		q = `"`
	}
	r := strings.NewReplacer(`\`, `\\`, q, `\`+q, "\n", `\n`, "\r", `\r`, "\t", `\t`)
	return q + r.Replace(s) + q
}

// ServiceSettings returns what a key service sets besides its provider: its address
// with places filled in (from places, else the values offered first), the variable
// its key is saved under, its model (model when given) and auth. It is empty for a
// preset without an address. An error describes a missing or malformed place.
func ServiceSettings(id string, places map[string]string, model string) (*Doc, error) {
	d := NewDoc()
	s, ok := ServiceByID(id)
	if !ok || s.APIBase == "" {
		return d, nil
	}
	base := s.APIBase
	for _, pv := range ServicePlaces(id) {
		value := strings.TrimSpace(places[pv.Name])
		if value == "" {
			value = strings.TrimSpace(pv.Value)
		}
		if p := PlaceProblem(pv.Name, value); p != "" {
			return nil, fmt.Errorf("%s", p)
		}
		base = strings.ReplaceAll(base, "{"+pv.Name+"}", value)
	}
	_ = d.Set("api_base", base)
	if s.APIKeyEnv != "" {
		_ = d.Set("api_key_env", s.APIKeyEnv)
	}
	if s.Model != "" {
		_ = d.Set("model", s.Model)
	}
	if s.Auth != "" {
		_ = d.Set("auth", s.Auth)
	}
	if model != "" {
		_ = d.Set("model", model)
	}
	return d, nil
}

// ServiceOf returns the preset an address belongs to, in whichever region or
// project it names; "" for an address of the person's own.
func ServiceOf(provider, apiBase string) string {
	base := strings.TrimRight(apiBase, "/")
	for _, s := range Services {
		own := s.APIBase
		if own == "" {
			own = DefaultsOf(s.Provider).APIBase
		}
		pattern := regexp.QuoteMeta(strings.TrimRight(own, "/"))
		for name, p := range Places {
			pattern = strings.ReplaceAll(pattern, regexp.QuoteMeta("{"+name+"}"), `(?:`+p.Pattern+`)`)
		}
		if s.Provider == provider && regexp.MustCompile(`^(?:`+pattern+`)$`).MatchString(base) {
			return s.ID
		}
	}
	return ""
}
