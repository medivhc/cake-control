// Command cakectl 是 cake-control 的命令行客户端。
//
// 子命令、退出码与参数名以 docs/DESIGN.md §10.4 为准。默认连接平台本地端点
// （Linux Unix socket / Windows named pipe）；TCP 开发模式通过 --server 与
// --token 访问；远程 HTTPS mTLS 通过 --server https:// 配合 --ca/
// --client-cert/--client-key（可选 --token）访问。
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	apiv1 "github.com/medivhc/cake-control/api/v1"
	"github.com/medivhc/cake-control/internal/platform"
	"github.com/medivhc/cake-control/internal/version"
)

const (
	exitOK              = 0
	exitFailed          = 1
	exitUsage           = 2
	exitDataPlaneDown   = 3
	exitRequiresRestart = 4
)

func main() { os.Exit(run(os.Args[1:])) }

func run(args []string) int { return runWithIO(args, os.Stdout, os.Stderr) }

func runWithIO(args []string, out, errOut io.Writer) int {
	if len(args) == 0 {
		usage(errOut)
		return exitUsage
	}
	switch args[0] {
	case "help", "-h", "--help":
		usage(out)
		return exitOK
	case "version":
		fmt.Fprintf(out, "cakectl %s (%s)\n", version.Version, version.Commit)
		return exitOK
	}
	globals, rest, err := extractGlobals(args)
	if err != nil {
		fmt.Fprintf(errOut, "cakectl: %v\n", err)
		usage(errOut)
		return exitUsage
	}
	if len(rest) == 0 {
		usage(errOut)
		return exitUsage
	}
	if rest[0] == "help" || rest[0] == "-h" || rest[0] == "--help" {
		usage(out)
		return exitOK
	}
	cl, err := newAPIClient(globals)
	if err != nil {
		fmt.Fprintf(errOut, "cakectl: %v\n", err)
		return exitUsage
	}
	return dispatch(rest, cl, out, errOut)
}

type globalOpts struct {
	socket     string
	server     string
	token      string
	ca         string
	clientCert string
	clientKey  string
}

// extractGlobals 允许 --socket/--server/--token/--ca/--client-cert/--client-key
// 出现在子命令前后任意位置。
func extractGlobals(args []string) (globalOpts, []string, error) {
	var g globalOpts
	rest := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		name, val, hasEq := a, "", false
		if k, v, ok := strings.Cut(a, "="); ok && strings.HasPrefix(a, "--") {
			name, val, hasEq = k, v, true
		}
		switch name {
		case "--socket", "--server", "--token", "--ca", "--client-cert", "--client-key":
			if !hasEq {
				if i+1 >= len(args) {
					return globalOpts{}, nil, fmt.Errorf("flag %s requires a value", name)
				}
				i++
				val = args[i]
			}
			switch name {
			case "--socket":
				g.socket = val
			case "--server":
				g.server = val
			case "--token":
				g.token = val
			case "--ca":
				g.ca = val
			case "--client-cert":
				g.clientCert = val
			case "--client-key":
				g.clientKey = val
			}
		default:
			rest = append(rest, a)
		}
	}
	return g, rest, nil
}

type apiClient struct {
	baseURL string
	token   string
	http    *http.Client
}

func newAPIClient(g globalOpts) (*apiClient, error) {
	hasTLSFlags := strings.TrimSpace(g.ca) != "" || strings.TrimSpace(g.clientCert) != "" || strings.TrimSpace(g.clientKey) != ""
	if strings.TrimSpace(g.server) != "" {
		u, err := url.Parse(strings.TrimSpace(g.server))
		if err != nil || u.Scheme == "" || u.Host == "" {
			return nil, fmt.Errorf("invalid --server URL %q", g.server)
		}
		if u.Scheme != "http" && u.Scheme != "https" {
			return nil, fmt.Errorf("--server must use http or https, got %q", u.Scheme)
		}
		client := &http.Client{Timeout: 30 * time.Second}
		if u.Scheme == "https" {
			tlsCfg, err := clientTLSConfig(g)
			if err != nil {
				return nil, err
			}
			transport := http.DefaultTransport.(*http.Transport).Clone()
			transport.TLSClientConfig = tlsCfg
			client.Transport = transport
		} else if hasTLSFlags {
			return nil, errors.New("--ca/--client-cert/--client-key require --server https://...")
		}
		return &apiClient{
			baseURL: strings.TrimRight(u.String(), "/"),
			token:   g.token,
			http:    client,
		}, nil
	}
	if hasTLSFlags {
		return nil, errors.New("--ca/--client-cert/--client-key require --server https://...")
	}
	socket := strings.TrimSpace(g.socket)
	if socket == "" {
		socket = platform.DefaultPaths().Socket
	}
	if socket == "" {
		return nil, errors.New("no local control endpoint configured; use --socket or --server")
	}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return platform.DialLocal(ctx, socket)
		},
	}
	return &apiClient{
		baseURL: "http://cake-control.local",
		http:    &http.Client{Transport: transport, Timeout: 60 * time.Second},
	}, nil
}

// clientTLSConfig 构造 mTLS 客户端配置：--ca 指定私有 CA（省略用系统根），
// --client-cert/--client-key 必须成对提供。最低 TLS 1.2，不提供跳过校验开关。
func clientTLSConfig(g globalOpts) (*tls.Config, error) {
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if caPath := strings.TrimSpace(g.ca); caPath != "" {
		caPEM, err := os.ReadFile(caPath)
		if err != nil {
			return nil, fmt.Errorf("read --ca: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caPEM) {
			return nil, fmt.Errorf("--ca %q contains no PEM certificates", caPath)
		}
		cfg.RootCAs = pool
	}
	certPath := strings.TrimSpace(g.clientCert)
	keyPath := strings.TrimSpace(g.clientKey)
	if (certPath == "") != (keyPath == "") {
		return nil, errors.New("--client-cert and --client-key must be provided together")
	}
	if certPath != "" {
		pair, err := tls.LoadX509KeyPair(certPath, keyPath)
		if err != nil {
			return nil, fmt.Errorf("load --client-cert/--client-key: %w", err)
		}
		cfg.Certificates = []tls.Certificate{pair}
	}
	return cfg, nil
}

// stream 发起长连接请求（SSE）：禁用整体 client timeout，保留与普通请求相同
// 的传输/TLS/mTLS/本地 socket 配置；调用方负责关闭响应体。
func (c *apiClient) stream(ctx context.Context, path string, headers map[string]string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "text/event-stream")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	client := *c.http
	client.Timeout = 0
	return client.Do(req)
}

func (c *apiClient) do(method, path string, body []byte) (int, []byte, error) {
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(context.Background(), method, c.baseURL+path, rdr)
	if err != nil {
		return 0, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, data, nil
}

func dispatch(args []string, cl *apiClient, out, errOut io.Writer) int {
	switch args[0] {
	case "policy":
		return cmdPolicy(args[1:], cl, out, errOut)
	case "state":
		if len(args) != 1 {
			usageLine(errOut, "state")
			return exitUsage
		}
		return callAndPrint(cl, http.MethodGet, "/v1/state", nil, out, errOut)
	case "link":
		if len(args) != 2 || (args[1] != "ls" && args[1] != "list") {
			usageLine(errOut, "link ls")
			return exitUsage
		}
		return callAndPrint(cl, http.MethodGet, "/v1/links", nil, out, errOut)
	case "autorate":
		return cmdAutorate(args[1:], cl, out, errOut)
	case "stats":
		return cmdStats(args[1:], cl, out, errOut)
	case "events":
		return cmdEvents(args[1:], cl, out, errOut)
	case "audit":
		return cmdAudit(args[1:], cl, out, errOut)
	case "doctor":
		if len(args) != 1 {
			usageLine(errOut, "doctor")
			return exitUsage
		}
		return cmdDoctor(cl, out, errOut)
	case "db":
		return cmdDB(args[1:], cl, out, errOut)
	default:
		fmt.Fprintf(errOut, "cakectl: 未知命令 %q\n", args[0])
		usage(errOut)
		return exitUsage
	}
}

func cmdPolicy(args []string, cl *apiClient, out, errOut io.Writer) int {
	if len(args) == 0 {
		usageLine(errOut, "policy validate|apply|get|revisions|rollback")
		return exitUsage
	}
	switch args[0] {
	case "validate":
		fs := newFlagSet("policy validate", errOut)
		file := fs.String("f", "", "policy JSON file")
		if fs.Parse(args[1:]) != nil || *file == "" || fs.NArg() != 0 {
			usageLine(errOut, "policy validate -f home.json")
			return exitUsage
		}
		data, doc, code := readPolicyFile(*file, errOut)
		if code != exitOK {
			return code
		}
		status, body, err := cl.do(http.MethodPost, "/v1/policies/"+url.PathEscape(doc.ID)+"/validate", data)
		if err != nil {
			fmt.Fprintf(errOut, "cakectl: %v\n", err)
			return exitDataPlaneDown
		}
		code = printResponse(status, body, out, errOut)
		if code != exitOK {
			return code
		}
		var res struct {
			Valid bool `json:"valid"`
		}
		if err := json.Unmarshal(body, &res); err == nil && !res.Valid {
			return exitFailed
		}
		return exitOK

	case "apply":
		fs := newFlagSet("policy apply", errOut)
		file := fs.String("f", "", "policy JSON file")
		activate := fs.Bool("activate", false, "activate the saved revision")
		if fs.Parse(args[1:]) != nil || *file == "" || fs.NArg() != 0 {
			usageLine(errOut, "policy apply -f home.json [--activate]")
			return exitUsage
		}
		data, doc, code := readPolicyFile(*file, errOut)
		if code != exitOK {
			return code
		}
		path := "/v1/policies/" + url.PathEscape(doc.ID)
		status, body, err := cl.do(http.MethodGet, path, nil)
		if err != nil {
			fmt.Fprintf(errOut, "cakectl: %v\n", err)
			return exitDataPlaneDown
		}
		method := http.MethodPut
		switch status {
		case http.StatusOK:
			method = http.MethodPut
		case http.StatusNotFound:
			method = http.MethodPost
			path = "/v1/policies"
		default:
			return printResponse(status, body, out, errOut)
		}
		status, body, err = cl.do(method, path, data)
		if err != nil {
			fmt.Fprintf(errOut, "cakectl: %v\n", err)
			return exitDataPlaneDown
		}
		if code := printResponse(status, body, out, errOut); code != exitOK {
			return code
		}
		if !*activate {
			return exitOK
		}
		return activatePolicy(cl, doc.ID, out, errOut)

	case "get":
		id := ""
		for _, a := range args[1:] {
			if a == "--json" || a == "-json" {
				continue
			}
			if strings.HasPrefix(a, "-") || id != "" {
				usageLine(errOut, "policy get <id> [--json]")
				return exitUsage
			}
			id = a
		}
		if id == "" {
			usageLine(errOut, "policy get <id> [--json]")
			return exitUsage
		}
		return callAndPrint(cl, http.MethodGet, "/v1/policies/"+url.PathEscape(id), nil, out, errOut)

	case "revisions":
		if len(args) != 2 {
			usageLine(errOut, "policy revisions <id>")
			return exitUsage
		}
		return callAndPrint(cl, http.MethodGet, "/v1/policies/"+url.PathEscape(args[1])+"/revisions", nil, out, errOut)

	case "rollback":
		if len(args) != 2 {
			usageLine(errOut, "policy rollback <id>")
			return exitUsage
		}
		return activateLikeCall(cl, http.MethodPost, "/v1/policies/"+url.PathEscape(args[1])+"/rollback", nil, out, errOut)

	default:
		usageLine(errOut, "policy validate|apply|get|revisions|rollback")
		return exitUsage
	}
}

func activatePolicy(cl *apiClient, id string, out, errOut io.Writer) int {
	return activateLikeCall(cl, http.MethodPost, "/v1/policies/"+url.PathEscape(id)+"/activate", nil, out, errOut)
}

func activateLikeCall(cl *apiClient, method, path string, body []byte, out, errOut io.Writer) int {
	status, resp, err := cl.do(method, path, body)
	if err != nil {
		fmt.Fprintf(errOut, "cakectl: %v\n", err)
		return exitDataPlaneDown
	}
	if code := printResponse(status, resp, out, errOut); code != exitOK {
		return code
	}
	if requiresRestart(resp) {
		return exitRequiresRestart
	}
	return exitOK
}

func readPolicyFile(path string, errOut io.Writer) ([]byte, apiv1.Document, int) {
	data, err := os.ReadFile(path)
	if err != nil {
		fmt.Fprintf(errOut, "cakectl: read policy: %v\n", err)
		return nil, apiv1.Document{}, exitFailed
	}
	doc, err := apiv1.DecodeDocument(data)
	if err != nil {
		fmt.Fprintf(errOut, "cakectl: decode policy: %v\n", err)
		return nil, apiv1.Document{}, exitFailed
	}
	return data, doc, exitOK
}

func cmdAutorate(args []string, cl *apiClient, out, errOut io.Writer) int {
	if len(args) == 0 {
		usageLine(errOut, "autorate status [--link wan0] | autorate set --link wan0 --mode hybrid")
		return exitUsage
	}
	switch args[0] {
	case "status":
		fs := newFlagSet("autorate status", errOut)
		link := fs.String("link", "", "filter by link")
		if fs.Parse(args[1:]) != nil || fs.NArg() != 0 {
			usageLine(errOut, "autorate status [--link wan0]")
			return exitUsage
		}
		status, body, err := cl.do(http.MethodGet, "/v1/autorate", nil)
		if err != nil {
			fmt.Fprintf(errOut, "cakectl: %v\n", err)
			return exitDataPlaneDown
		}
		if status < 200 || status >= 300 {
			return printResponse(status, body, out, errOut)
		}
		if *link == "" {
			_, _ = out.Write(ensureNL(body))
			return exitOK
		}
		filtered, found, err := filterAutorateLink(body, *link)
		if err != nil {
			fmt.Fprintf(errOut, "cakectl: decode autorate response: %v\n", err)
			return exitFailed
		}
		if !found {
			fmt.Fprintf(errOut, "cakectl: autorate link %q not found\n", *link)
			return exitFailed
		}
		_, _ = out.Write(ensureNL(filtered))
		return exitOK

	case "set":
		fs := newFlagSet("autorate set", errOut)
		link := fs.String("link", "", "link id")
		mode := fs.String("mode", "", "off|cake-ingress|codel|hybrid")
		if fs.Parse(args[1:]) != nil || *link == "" || *mode == "" || fs.NArg() != 0 {
			usageLine(errOut, "autorate set --link wan0 --mode hybrid")
			return exitUsage
		}
		payload, _ := json.Marshal(map[string]string{"mode": *mode})
		return callAndPrint(cl, http.MethodPost, "/v1/autorate/"+url.PathEscape(*link), payload, out, errOut)

	default:
		usageLine(errOut, "autorate status [--link wan0] | autorate set --link wan0 --mode hybrid")
		return exitUsage
	}
}

func filterAutorateLink(body []byte, link string) ([]byte, bool, error) {
	var env map[string]json.RawMessage
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, false, err
	}
	var links []json.RawMessage
	if raw, ok := env["links"]; ok {
		if err := json.Unmarshal(raw, &links); err != nil {
			return nil, false, err
		}
	}
	kept := make([]json.RawMessage, 0, 1)
	for _, item := range links {
		var meta struct {
			LinkID string `json:"link_id"`
		}
		if err := json.Unmarshal(item, &meta); err != nil {
			return nil, false, err
		}
		if meta.LinkID == link {
			kept = append(kept, item)
		}
	}
	if len(kept) == 0 {
		return nil, false, nil
	}
	rawLinks, err := json.Marshal(kept)
	if err != nil {
		return nil, false, err
	}
	env["links"] = rawLinks
	out, err := json.Marshal(env)
	return out, true, err
}

func cmdStats(args []string, cl *apiClient, out, errOut io.Writer) int {
	fs := newFlagSet("stats", errOut)
	window := fs.String("window", "", "time window, e.g. 5m")
	if fs.Parse(args) != nil || fs.NArg() != 0 {
		usageLine(errOut, "stats [--window 5m]")
		return exitUsage
	}
	path := "/v1/stats"
	if *window != "" {
		path += "?" + url.Values{"window": {*window}}.Encode()
	}
	status, body, err := cl.do(http.MethodGet, path, nil)
	if err != nil {
		fmt.Fprintf(errOut, "cakectl: %v\n", err)
		return exitDataPlaneDown
	}
	if code := printResponse(status, body, out, errOut); code != exitOK {
		return code
	}
	var res struct {
		Available bool `json:"available"`
	}
	if err := json.Unmarshal(body, &res); err == nil && !res.Available {
		return exitDataPlaneDown
	}
	return exitOK
}

func cmdEvents(args []string, cl *apiClient, out, errOut io.Writer) int {
	fs := newFlagSet("events", errOut)
	follow := fs.Bool("follow", false, "follow events (SSE)")
	limit := fs.Int("limit", 0, "max events")
	lastEventID := fs.String("last-event-id", "", "resume SSE after persisted event ID")
	if fs.Parse(args) != nil || fs.NArg() != 0 {
		usageLine(errOut, "events [--limit N] [--follow [--last-event-id ID]]")
		return exitUsage
	}
	path := "/v1/events"
	if *follow {
		var headers map[string]string
		if raw := strings.TrimSpace(*lastEventID); raw != "" {
			id, err := strconv.ParseInt(raw, 10, 64)
			if err != nil || id < 0 {
				fmt.Fprintf(errOut, "cakectl: --last-event-id must be a non-negative integer, got %q\n", raw)
				return exitUsage
			}
			headers = map[string]string{"Last-Event-ID": strconv.FormatInt(id, 10)}
		}
		q := url.Values{"stream": {"1"}}
		if *limit > 0 {
			q.Set("limit", strconv.Itoa(*limit))
		}
		return followEvents(cl, path+"?"+q.Encode(), headers, out, errOut)
	}
	if strings.TrimSpace(*lastEventID) != "" {
		fmt.Fprintln(errOut, "cakectl: --last-event-id requires --follow")
		return exitUsage
	}
	if *limit > 0 {
		path += "?" + url.Values{"limit": {fmt.Sprint(*limit)}}.Encode()
	}
	return callAndPrint(cl, http.MethodGet, path, nil, out, errOut)
}

// followEvents 消费 SSE 流，把每个事件的 data JSON 作为一行输出（NDJSON）。
// 连接被服务端正常关闭返回 0；非 2xx 按通用错误映射退出；流解析/传输错误
// 返回数据面/服务不可用（3）。
func followEvents(cl *apiClient, path string, headers map[string]string, out, errOut io.Writer) int {
	resp, err := cl.stream(context.Background(), path, headers)
	if err != nil {
		fmt.Fprintf(errOut, "cakectl: %v\n", err)
		return exitDataPlaneDown
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		return printResponse(resp.StatusCode, data, out, errOut)
	}
	ct := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Type")))
	if !strings.HasPrefix(ct, "text/event-stream") {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		fmt.Fprintf(errOut, "cakectl: expected text/event-stream, got %q\n", resp.Header.Get("Content-Type"))
		if len(bytes.TrimSpace(data)) > 0 {
			_, _ = errOut.Write(ensureNL(data))
		}
		return exitFailed
	}
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 1<<20)
	var dataLines []string
	emit := func() error {
		if len(dataLines) == 0 {
			return nil
		}
		payload := strings.Join(dataLines, "\n")
		dataLines = dataLines[:0]
		_, err := io.WriteString(out, payload+"\n")
		return err
	}
	for scanner.Scan() {
		line := strings.TrimSuffix(scanner.Text(), "\r")
		if line == "" {
			if err := emit(); err != nil {
				fmt.Fprintf(errOut, "cakectl: write output: %v\n", err)
				return exitFailed
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		field, val, found := strings.Cut(line, ":")
		if found && strings.HasPrefix(val, " ") {
			val = val[1:]
		}
		if field == "data" {
			dataLines = append(dataLines, val)
		}
	}
	if err := scanner.Err(); err != nil {
		fmt.Fprintf(errOut, "cakectl: %v\n", err)
		return exitDataPlaneDown
	}
	if err := emit(); err != nil {
		fmt.Fprintf(errOut, "cakectl: write output: %v\n", err)
		return exitFailed
	}
	return exitOK
}

func cmdAudit(args []string, cl *apiClient, out, errOut io.Writer) int {
	fs := newFlagSet("audit", errOut)
	since := fs.String("since", "", "duration (1h) or RFC3339 timestamp")
	action := fs.String("action", "", "filter action")
	actor := fs.String("actor", "", "filter actor")
	limit := fs.Int("limit", 0, "max entries")
	if fs.Parse(args) != nil || fs.NArg() != 0 {
		usageLine(errOut, "audit [--since 1h] [--limit N]")
		return exitUsage
	}
	q := url.Values{}
	if *since != "" {
		if d, err := time.ParseDuration(*since); err == nil {
			q.Set("since", time.Now().Add(-d).UTC().Format(time.RFC3339))
		} else if t, err := time.Parse(time.RFC3339, *since); err == nil {
			q.Set("since", t.UTC().Format(time.RFC3339))
		} else {
			fmt.Fprintf(errOut, "cakectl: invalid --since %q (want duration like 1h or RFC3339)\n", *since)
			return exitUsage
		}
	}
	if *action != "" {
		q.Set("action", *action)
	}
	if *actor != "" {
		q.Set("actor", *actor)
	}
	if *limit > 0 {
		q.Set("limit", fmt.Sprint(*limit))
	}
	path := "/v1/audit"
	if enc := q.Encode(); enc != "" {
		path += "?" + enc
	}
	return callAndPrint(cl, http.MethodGet, path, nil, out, errOut)
}

func cmdDB(args []string, cl *apiClient, out, errOut io.Writer) int {
	if len(args) == 0 {
		usageLine(errOut, "db backup --to PATH | db verify --file PATH | db migrate")
		return exitUsage
	}
	switch args[0] {
	case "backup":
		fs := newFlagSet("db backup", errOut)
		to := fs.String("to", "", "backup destination path")
		if fs.Parse(args[1:]) != nil || *to == "" || fs.NArg() != 0 {
			usageLine(errOut, "db backup --to /var/backups/cake-control.db")
			return exitUsage
		}
		payload, _ := json.Marshal(map[string]string{"path": *to})
		return callAndPrint(cl, http.MethodPost, "/v1/db/backup", payload, out, errOut)
	case "verify":
		fs := newFlagSet("db verify", errOut)
		file := fs.String("file", "", "backup file path on the server host")
		if fs.Parse(args[1:]) != nil || *file == "" || fs.NArg() != 0 {
			usageLine(errOut, "db verify --file /var/backups/cake-control.db")
			return exitUsage
		}
		payload, _ := json.Marshal(map[string]string{"path": *file})
		return callAndPrint(cl, http.MethodPost, "/v1/db/verify", payload, out, errOut)
	case "migrate":
		fs := newFlagSet("db migrate", errOut)
		if fs.Parse(args[1:]) != nil || fs.NArg() != 0 {
			usageLine(errOut, "db migrate")
			return exitUsage
		}
		return callAndPrint(cl, http.MethodPost, "/v1/db/migrate", nil, out, errOut)
	default:
		usageLine(errOut, "db backup --to PATH | db verify --file PATH | db migrate")
		return exitUsage
	}
}

func cmdDoctor(cl *apiClient, out, errOut io.Writer) int {
	code := exitOK
	versionStatus, versionBody, err := cl.do(http.MethodGet, "/v1/version", nil)
	if err != nil {
		fmt.Fprintf(out, "[fail] control: %v\n", err)
		return exitDataPlaneDown
	}
	if versionStatus == http.StatusOK {
		var v struct {
			APIVersion string `json:"apiVersion"`
			Version    string `json:"version"`
			Commit     string `json:"commit"`
		}
		if json.Unmarshal(versionBody, &v) == nil {
			fmt.Fprintf(out, "[ok]   control: version=%s commit=%s api=%s\n", v.Version, v.Commit, v.APIVersion)
		} else {
			fmt.Fprintf(out, "[ok]   control: reachable\n")
		}
	} else {
		fmt.Fprintf(out, "[fail] control: HTTP %d\n", versionStatus)
		code = exitFailed
	}

	readyStatus, readyBody, err := cl.do(http.MethodGet, "/v1/readyz", nil)
	if err != nil {
		fmt.Fprintf(out, "[fail] readyz: %v\n", err)
		code = exitDataPlaneDown
	} else if readyStatus == http.StatusOK {
		fmt.Fprintln(out, "[ok]   readyz: ready")
	} else {
		fmt.Fprintf(out, "[fail] readyz: HTTP %d %s\n", readyStatus, compactJSON(readyBody))
		if code == exitOK {
			code = exitFailed
		}
	}

	stateStatus, stateBody, err := cl.do(http.MethodGet, "/v1/state", nil)
	if err != nil {
		fmt.Fprintf(out, "[fail] state: %v\n", err)
		code = exitDataPlaneDown
	} else if stateStatus == http.StatusOK {
		var st struct {
			Generation        uint64                        `json:"generation"`
			AppliedGeneration uint64                        `json:"applied_generation"`
			Status            string                        `json:"status"`
			PolicyID          string                        `json:"policy_id"`
			Revision          int64                         `json:"revision"`
			LastError         string                        `json:"last_error"`
			RequiresRestart   bool                          `json:"requires_restart"`
			Capabilities      map[string]apiv1.Capabilities `json:"capabilities"`
		}
		if json.Unmarshal(stateBody, &st) == nil {
			line := fmt.Sprintf("[ok]   state: generation=%d applied=%d status=%s", st.Generation, st.AppliedGeneration, st.Status)
			if st.PolicyID != "" {
				line += fmt.Sprintf(" policy=%s rev%d", st.PolicyID, st.Revision)
			}
			if st.RequiresRestart {
				line += " requires_restart=true"
			}
			if st.LastError != "" {
				line += " last_error=" + st.LastError
			}
			fmt.Fprintln(out, line)
			names := make([]string, 0, len(st.Capabilities))
			for name := range st.Capabilities {
				names = append(names, name)
			}
			sort.Strings(names)
			for _, name := range names {
				caps := st.Capabilities[name]
				tag, summary := "[ok]  ", fmt.Sprintf("proto=%d features=%s", caps.Proto, strings.Join(caps.Features, ","))
				if contains(caps.Limitations, "render-only") || contains(caps.Features, "config-render") {
					tag = "[warn]"
					summary += " (config-render only; requires restart)"
				}
				fmt.Fprintf(out, "%s dataplane %s: %s\n", tag, name, summary)
			}
		} else {
			fmt.Fprintln(out, "[warn] state: non-JSON response")
		}
	} else {
		fmt.Fprintf(out, "[fail] state: HTTP %d %s\n", stateStatus, compactJSON(stateBody))
		if code == exitOK {
			code = exitFailed
		}
	}

	det := platform.Detect()
	adminText := "admin=false"
	if det.Admin {
		adminText = "admin=true"
	}
	fmt.Fprintf(out, "[ok]   platform: %s/%s %s features=%s\n", det.OS, det.Arch, adminText, strings.Join(det.Features, ","))
	return code
}

func contains(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

func compactJSON(body []byte) string {
	b := bytes.TrimSpace(body)
	if len(b) > 200 {
		b = b[:200]
	}
	return string(b)
}

func callAndPrint(cl *apiClient, method, path string, body []byte, out, errOut io.Writer) int {
	status, resp, err := cl.do(method, path, body)
	if err != nil {
		fmt.Fprintf(errOut, "cakectl: %v\n", err)
		return exitDataPlaneDown
	}
	return printResponse(status, resp, out, errOut)
}

func printResponse(status int, body []byte, out, errOut io.Writer) int {
	w := out
	if status < 200 || status >= 300 {
		w = errOut
	}
	_, _ = w.Write(ensureNL(body))
	if status >= 200 && status < 300 {
		return exitOK
	}
	return exitForError(status, body)
}

func exitForError(status int, body []byte) int {
	if status == http.StatusServiceUnavailable {
		return exitDataPlaneDown
	}
	if status == http.StatusConflict || status == http.StatusUnprocessableEntity || status == http.StatusBadRequest {
		if requiresRestart(body) || strings.Contains(string(body), "requires_restart") ||
			strings.Contains(strings.ToLower(string(body)), "requires restart") {
			return exitRequiresRestart
		}
	}
	return exitFailed
}

func requiresRestart(body []byte) bool {
	var res struct {
		RequiresRestart bool `json:"requires_restart"`
	}
	return json.Unmarshal(body, &res) == nil && res.RequiresRestart
}

func ensureNL(b []byte) []byte {
	if len(b) == 0 {
		return []byte("\n")
	}
	if b[len(b)-1] != '\n' {
		return append(append([]byte(nil), b...), '\n')
	}
	return b
}

func newFlagSet(name string, errOut io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(errOut)
	fs.Usage = func() {}
	return fs
}

func usageLine(w io.Writer, line string) {
	fmt.Fprintf(w, "cakectl: 用法：cakectl %s\n", line)
}

func usage(w io.Writer) {
	fmt.Fprint(w, `cakectl 控制 cake-control。

用法：
  cakectl [--socket PATH | --server URL [--token TOKEN] [--ca CA.pem --client-cert CERT.pem --client-key KEY.pem]] <command>
  cakectl policy validate -f home.json
  cakectl policy apply -f home.json [--activate]
  cakectl policy get <id> [--json]
  cakectl policy revisions <id>
  cakectl policy rollback <id>
  cakectl state
  cakectl link ls
  cakectl autorate status [--link wan0]
  cakectl autorate set --link wan0 --mode hybrid
  cakectl stats [--window 5m]
  cakectl events [--limit N] [--follow [--last-event-id ID]]
  cakectl audit [--since 1h] [--limit N]
  cakectl doctor
  cakectl db backup --to /var/backups/cake-control.db
  cakectl db verify --file /var/backups/cake-control.db
  cakectl db migrate
  cakectl version

传输：默认连接平台本地端点（Linux Unix socket / Windows named pipe）；
--server http://127.0.0.1:8080 使用显式 loopback TCP 开发模式并需 --token Bearer 认证；
--server https://HOST:8443 使用远程 mTLS，需 --ca 与 --client-cert/--client-key
（服务端同时配置 auth_token 时还需 --token）。

退出码：0 成功；1 校验/应用失败；2 用法错误；3 数据面不可用；4 需要重启。
`)
}
