// Command vpn-switcher serves a tiny web UI (exposed over the tailnet via
// `tailscale serve`) to change the VPN exit location without SSH.
//
// The locations on offer come from Gluetun's own server list for the
// configured provider and VPN type (./gluetun/servers/<provider>.json),
// optionally narrowed by SWITCHER_COUNTRIES in .env. Most providers list
// countries; a few list only regions or cities, and the switcher then writes
// SERVER_REGIONS or SERVER_CITIES instead of SERVER_COUNTRIES.
//
// On selection it rewrites that one line in the project's .env file and
// recreates the gluetun container via `docker compose up -d gluetun`.
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

type config struct {
	envFile     string
	composeFile string
	project     string
	serversDir  string
	gluetunURL  string
	listen      string
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func main() {
	cfg := config{
		envFile:     env("ENV_FILE", "/project/.env"),
		composeFile: env("COMPOSE_FILE", "/project/docker-compose.yml"),
		project:     env("COMPOSE_PROJECT_NAME", "vpn-ts"),
		gluetunURL:  env("GLUETUN_URL", "http://172.28.0.2:8000"),
		listen:      env("LISTEN", ":8080"),
	}
	cfg.serversDir = env("SERVERS_DIR", filepath.Join(filepath.Dir(cfg.envFile), "gluetun", "servers"))

	http.HandleFunc("/", cfg.handleIndex)
	http.HandleFunc("/set", cfg.handleSet)

	log.Printf("vpn-switcher listening on %s (project=%s, servers=%s)", cfg.listen, cfg.project, cfg.serversDir)
	log.Fatal(http.ListenAndServe(cfg.listen, nil))
}

// readEnv parses KEY=VALUE lines from .env. It is read on every request, so
// edits to .env (provider, allow-list) apply without restarting the switcher.
func (c config) readEnv() map[string]string {
	vals := map[string]string{}
	data, err := os.ReadFile(c.envFile)
	if err != nil {
		return vals
	}
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
			v = v[1 : len(v)-1]
		}
		vals[strings.TrimSpace(k)] = v
	}
	return vals
}

// locField is one way a provider's servers can be located, in order of
// preference, with the Gluetun variable that selects it.
type locField struct {
	JSON, EnvKey, Label, Plural string
}

var locFields = []locField{
	{"country", "SERVER_COUNTRIES", "country", "countries"},
	{"region", "SERVER_REGIONS", "region", "regions"},
	{"city", "SERVER_CITIES", "city", "cities"},
}

// choices is what the page offers: the location field in use, the allowed
// names (also the server-side allow-list for /set) and any warnings.
type choices struct {
	Provider string
	VPNType  string
	Field    locField
	Names    []string
	Notes    []string
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// serverLocations reads Gluetun's server list for the provider and returns,
// for the first location field that has values, the distinct names of the
// servers matching the VPN type.
func (c config) serverLocations(provider, vpnType string) (locField, []string, error) {
	if provider == "" || provider != filepath.Base(provider) || strings.HasPrefix(provider, ".") {
		return locField{}, nil, fmt.Errorf("invalid provider name %q", provider)
	}
	path := filepath.Join(c.serversDir, provider+".json")
	data, err := os.ReadFile(path)
	if err != nil {
		return locField{}, nil, fmt.Errorf("no server list at %s (it appears after gluetun's first start)", path)
	}
	var f struct {
		Servers []map[string]any `json:"servers"`
	}
	if err := json.Unmarshal(data, &f); err != nil {
		return locField{}, nil, fmt.Errorf("parse %s: %w", path, err)
	}
	for _, lf := range locFields {
		seen := map[string]bool{}
		for _, s := range f.Servers {
			if t, _ := s["vpn"].(string); t != "" && t != vpnType {
				continue
			}
			if name, _ := s[lf.JSON].(string); name != "" {
				seen[name] = true
			}
		}
		if len(seen) > 0 {
			names := make([]string, 0, len(seen))
			for n := range seen {
				names = append(names, n)
			}
			sort.Strings(names)
			return lf, names, nil
		}
	}
	return locField{}, nil, fmt.Errorf("%s has no %s servers with a country, region or city in %s", provider, vpnType, path)
}

func (c config) choices() choices {
	e := c.readEnv()
	ch := choices{
		Provider: strings.ToLower(e["VPN_SERVICE_PROVIDER"]),
		VPNType:  strings.ToLower(e["VPN_TYPE"]),
		Field:    locFields[0],
	}
	if ch.Provider == "" {
		ch.Provider = "protonvpn" // same defaults as docker-compose.yml
	}
	if ch.VPNType == "" {
		ch.VPNType = "wireguard"
	}
	allow := splitList(e["SWITCHER_COUNTRIES"])

	field, names, err := c.serverLocations(ch.Provider, ch.VPNType)
	if err != nil {
		if len(allow) == 0 {
			ch.Notes = append(ch.Notes, err.Error()+"; set SWITCHER_COUNTRIES in .env to list locations by hand.")
			return ch
		}
		// No list to check against: trust the hand-written allow-list.
		ch.Notes = append(ch.Notes, err.Error()+"; using SWITCHER_COUNTRIES as written.")
		sort.Strings(allow)
		ch.Names = allow
		return ch
	}
	ch.Field = field
	if len(allow) == 0 {
		ch.Names = names
		return ch
	}
	// Narrow to the allow-list, mapping case-insensitively to the
	// provider's spelling; report entries the provider doesn't have.
	canon := map[string]string{}
	for _, n := range names {
		canon[strings.ToLower(n)] = n
	}
	var unknown []string
	for _, a := range allow {
		if n, ok := canon[strings.ToLower(a)]; ok {
			ch.Names = append(ch.Names, n)
		} else {
			unknown = append(unknown, a)
		}
	}
	sort.Strings(ch.Names)
	if len(unknown) > 0 {
		ch.Notes = append(ch.Notes, fmt.Sprintf("SWITCHER_COUNTRIES entries not offered by %s (%s) were ignored: %s",
			ch.Provider, field.Plural, strings.Join(unknown, ", ")))
	}
	return ch
}

func (ch choices) allowed(name string) bool {
	for _, n := range ch.Names {
		if n == name {
			return true
		}
	}
	return false
}

// egress queries Gluetun's control server for the live public IP + country.
func (c config) egress() string {
	client := http.Client{Timeout: 4 * time.Second}
	resp, err := client.Get(c.gluetunURL + "/v1/publicip/ip")
	if err != nil {
		return "unknown (gluetun unreachable)"
	}
	defer resp.Body.Close()
	var v struct {
		PublicIP string `json:"public_ip"`
		Country  string `json:"country"`
		City     string `json:"city"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		return "unknown"
	}
	parts := []string{}
	if v.Country != "" {
		parts = append(parts, v.Country)
	}
	if v.City != "" {
		parts = append(parts, v.City)
	}
	if v.PublicIP != "" {
		parts = append(parts, "("+v.PublicIP+")")
	}
	if len(parts) == 0 {
		return "unknown"
	}
	return strings.Join(parts, " ")
}

// setEnvKey rewrites KEY=value in .env (appending the line if missing).
func (c config) setEnvKey(key, value string) error {
	data, err := os.ReadFile(c.envFile)
	if err != nil {
		return fmt.Errorf("read env: %w", err)
	}
	re := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(key) + `=.*$`)
	line := key + "=" + value
	var out string
	if re.Match(data) {
		out = re.ReplaceAllLiteralString(string(data), line)
	} else {
		out = strings.TrimRight(string(data), "\n") + "\n" + line + "\n"
	}
	return os.WriteFile(c.envFile, []byte(out), 0o600)
}

// recreateGluetun applies the new env by recreating just the gluetun service.
func (c config) recreateGluetun() (string, error) {
	cmd := exec.Command("docker", "compose",
		"-f", c.composeFile, "-p", c.project,
		"up", "-d", "--force-recreate", "gluetun")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (c config) page(ch choices) pageData {
	return pageData{
		Choices: ch,
		Current: c.readEnv()[ch.Field.EnvKey],
	}
}

func (c config) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	data := c.page(c.choices())
	data.Egress = c.egress()
	render(w, data)
}

func (c config) handleSet(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ch := c.choices()
	name := strings.TrimSpace(r.FormValue("location"))
	if !ch.allowed(name) {
		http.Error(w, "unknown location", http.StatusBadRequest)
		return
	}
	if err := c.setEnvKey(ch.Field.EnvKey, name); err != nil {
		http.Error(w, "failed to update config: "+err.Error(), http.StatusInternalServerError)
		return
	}
	log.Printf("switching %s to %s; recreating gluetun...", ch.Field.EnvKey, name)
	out, err := c.recreateGluetun()
	data := c.page(ch)
	data.Egress = "reconnecting..."
	data.Message = fmt.Sprintf("Switched to %s. Gluetun is reconnecting (give it ~15-30s).", name)
	data.Log = out
	if err != nil {
		data.Message = "Updated .env but failed to recreate gluetun: " + err.Error()
		data.Error = true
	}
	render(w, data)
}

type pageData struct {
	Choices choices
	Current string
	Egress  string
	Message string
	Log     string
	Error   bool
}

// Up to this many locations are shown as buttons; more get a dropdown.
const maxButtons = 24

func render(w http.ResponseWriter, d pageData) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := tmpl.Execute(w, d); err != nil {
		log.Printf("template: %v", err)
	}
}

var tmpl = template.Must(template.New("page").Funcs(template.FuncMap{
	"buttons": func(n []string) bool { return len(n) <= maxButtons },
}).Parse(`<!doctype html>
<html lang="en"><head>
<meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>VPN exit location</title>
<style>
  body{font-family:system-ui,sans-serif;max-width:640px;margin:2rem auto;padding:0 1rem;color:#222}
  h1{font-size:1.4rem}
  .card{border:1px solid #ddd;border-radius:8px;padding:1rem;margin:1rem 0}
  .grid{display:grid;grid-template-columns:repeat(auto-fill,minmax(150px,1fr));gap:.5rem}
  button,select{padding:.6rem;border:1px solid #bbb;border-radius:6px;background:#f7f7f7;font-size:.95rem}
  button{cursor:pointer}
  button:hover{background:#eee}
  button.cur{border-color:#2a7;background:#e8f8ef;font-weight:600}
  .row{display:flex;gap:.5rem}
  .row select{flex:1}
  .msg{padding:.75rem;border-radius:6px;background:#eef6ff;border:1px solid #bcd;margin:.5rem 0}
  .err{background:#fdecec;border-color:#e0a6a6}
  pre{background:#f4f4f4;padding:.5rem;border-radius:6px;overflow:auto;font-size:.8rem}
  .muted{color:#777;font-size:.9rem}
</style></head><body>
<h1>VPN exit location</h1>
{{if .Message}}<div class="msg {{if .Error}}err{{end}}">{{.Message}}</div>{{end}}
{{range .Choices.Notes}}<div class="msg err">{{.}}</div>{{end}}
<div class="card">
  <div>Configured {{.Choices.Field.Label}}: <strong>{{if .Current}}{{.Current}}{{else}}(any){{end}}</strong></div>
  <div class="muted">Live egress: {{.Egress}}</div>
  <div class="muted">Provider: {{.Choices.Provider}} ({{.Choices.VPNType}}), {{len .Choices.Names}} {{.Choices.Field.Plural}} on offer</div>
</div>
{{if .Choices.Names}}
<form method="post" action="/set">
{{if buttons .Choices.Names}}
  <div class="grid">
  {{range .Choices.Names}}
    <button name="location" value="{{.}}" class="{{if eq . $.Current}}cur{{end}}">{{.}}</button>
  {{end}}
  </div>
{{else}}
  <div class="row">
    <select name="location">
    {{range .Choices.Names}}<option value="{{.}}" {{if eq . $.Current}}selected{{end}}>{{.}}</option>{{end}}
    </select>
    <button>Switch</button>
  </div>
{{end}}
</form>
{{end}}
{{if .Log}}<details><summary>compose output</summary><pre>{{.Log}}</pre></details>{{end}}
</body></html>`))
