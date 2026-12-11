package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
)

// Kubernetes cannot pull from a registry other than ACR with the kubelet's
// managed identity, so pull-secret does the equivalent: it gets an Entra token
// with whatever Azure identity it runs as (workload identity in a pod) and
// keeps a kubernetes.io/dockerconfigjson Secret holding that token up to date.
// ociless accepts the Entra token as the password, so the Secret carries no
// long-lived credential.

const saDir = "/var/run/secrets/kubernetes.io/serviceaccount"

// pullSecret: ociless pull-secret -registry URL [-namespace a,b] [-name N] [-interval 20m] [-out FILE]
func pullSecret(args []string) error {
	fs := flag.NewFlagSet("pull-secret", flag.ExitOnError)
	reg := fs.String("registry", env("OCILESS_URL", ""), "registry URL (or OCILESS_URL)")
	name := fs.String("name", env("OCILESS_PULL_SECRET", "ociless-pull"), "Secret name (or OCILESS_PULL_SECRET)")
	nsList := fs.String("namespace", env("OCILESS_PULL_NAMESPACES", ""), "comma-separated namespaces to write the Secret to (or OCILESS_PULL_NAMESPACES); default: the pod's own")
	interval := fs.Duration("interval", 0, "refresh every interval and keep running (e.g. 20m); 0: write once and exit")
	static := fs.String("token", env("OCILESS_TOKEN", ""), "a static pull token to distribute instead of an Entra token (or OCILESS_TOKEN)")
	out := fs.String("out", "", "write the dockerconfigjson to this file ('-' for stdout) instead of a Kubernetes Secret")
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: ociless pull-secret -registry URL [-namespace a,b] [-name ociless-pull] [-interval 20m] [-out FILE|-]")
		fmt.Fprintln(os.Stderr, "Keeps an image pull Secret holding a fresh Entra token for the registry.")
		fs.PrintDefaults()
	}
	_ = fs.Parse(args)
	if *reg == "" {
		fs.Usage()
		return errors.New("set -registry or OCILESS_URL")
	}
	base := *reg
	if !strings.Contains(base, "://") {
		base = "https://" + base
	}
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return fmt.Errorf("bad registry URL %q", *reg)
	}
	c := &client{base: strings.TrimSuffix(base, "/"), http: &http.Client{Timeout: time.Minute}}

	var write func(ctx context.Context, cfg []byte) error
	if *out != "" {
		write = func(_ context.Context, cfg []byte) error {
			if *out == "-" {
				_, err := os.Stdout.Write(append(cfg, '\n'))
				return err
			}
			return os.WriteFile(*out, cfg, 0o600)
		}
	} else {
		k, err := inCluster()
		if err != nil {
			return fmt.Errorf("%w (use -out outside a cluster)", err)
		}
		namespaces := list(*nsList)
		if len(namespaces) == 0 {
			namespaces = []string{k.namespace}
		}
		write = func(ctx context.Context, cfg []byte) error {
			var errs []error
			for _, ns := range namespaces {
				if err := k.applySecret(ctx, ns, *name, cfg); err != nil {
					errs = append(errs, fmt.Errorf("namespace %s: %w", ns, err))
				}
			}
			return errors.Join(errs...)
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	log := logger()
	refresh := func() (time.Time, error) {
		var tok azcore.AccessToken
		if *static != "" {
			tok.Token = *static
		} else if tok, err = c.entraAccessToken(ctx); err != nil {
			return time.Time{}, err
		}
		cfg, err := dockerConfigJSON(u.Host, tok.Token)
		if err != nil {
			return time.Time{}, err
		}
		return tok.ExpiresOn, write(ctx, cfg)
	}
	if *interval <= 0 {
		exp, err := refresh()
		if err == nil && *out != "-" {
			log.Info("pull secret written", "registry", u.Host, "name", *name, "expires", expiry(exp))
		}
		return err
	}
	for {
		wait := *interval
		if exp, err := refresh(); err != nil {
			log.Error("pull secret refresh failed; retrying", "err", err)
			wait = min(wait, 30*time.Second)
		} else {
			log.Info("pull secret refreshed", "registry", u.Host, "name", *name, "expires", expiry(exp))
			if left := time.Until(exp) / 2; !exp.IsZero() && left > 0 && left < wait {
				log.Warn("token expires sooner than the interval; refreshing earlier", "expires", exp)
				wait = left
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(wait):
		}
	}
}

func expiry(t time.Time) string {
	if t.IsZero() {
		return "never (static token)"
	}
	return t.Format(time.RFC3339)
}

// dockerConfigJSON is the .dockerconfigjson of an image pull Secret.
func dockerConfigJSON(host, token string) ([]byte, error) {
	const user = "00000000-0000-0000-0000-000000000000"
	type entry struct {
		Username string `json:"username"`
		Password string `json:"password"`
		Auth     string `json:"auth"`
	}
	return json.Marshal(map[string]map[string]entry{"auths": {host: {
		Username: user,
		Password: token,
		Auth:     base64.StdEncoding.EncodeToString([]byte(user + ":" + token)),
	}}})
}

// kube is the little of the Kubernetes API that pull-secret needs.
type kube struct {
	base, token, namespace string
	http                   *http.Client
}

func inCluster() (*kube, error) {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" {
		return nil, errors.New("not running in a Kubernetes pod")
	}
	ca, err := os.ReadFile(saDir + "/ca.crt")
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(ca)
	ns, _ := os.ReadFile(saDir + "/namespace")
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	return &kube{
		base:      "https://" + host + ":" + port,
		namespace: strings.TrimSpace(string(ns)),
		http: &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
		}},
	}, nil
}

// applySecret replaces the Secret, or creates it when it doesn't exist.
func (k *kube) applySecret(ctx context.Context, ns, name string, cfg []byte) error {
	secret := map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"type":       "kubernetes.io/dockerconfigjson",
		"metadata": map[string]any{
			"name":      name,
			"namespace": ns,
			"labels":    map[string]string{"app.kubernetes.io/managed-by": "ociless"},
		},
		"data": map[string]string{".dockerconfigjson": base64.StdEncoding.EncodeToString(cfg)},
	}
	coll := k.base + "/api/v1/namespaces/" + url.PathEscape(ns) + "/secrets"
	status, err := k.send(ctx, http.MethodPut, coll+"/"+url.PathEscape(name), secret)
	if status == http.StatusNotFound {
		_, err = k.send(ctx, http.MethodPost, coll, secret)
	}
	return err
}

func (k *kube) send(ctx context.Context, method, u string, body any) (int, error) {
	b, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, method, u, bytes.NewReader(b))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	// The projected service account token rotates: read it every time.
	tok := k.token
	if tok == "" {
		t, err := os.ReadFile(saDir + "/token")
		if err != nil {
			return 0, err
		}
		tok = strings.TrimSpace(string(t))
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := k.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode >= 300 {
		var st struct{ Message string }
		if json.Unmarshal(msg, &st) == nil && st.Message != "" {
			return resp.StatusCode, fmt.Errorf("%s %s: %s", method, resp.Status, st.Message)
		}
		return resp.StatusCode, fmt.Errorf("%s %s", method, resp.Status)
	}
	return resp.StatusCode, nil
}
