package sessions

import (
	"context"
	"encoding/json"
	"net/url"
	"path/filepath"
	"strings"
)

// Kubernetes runs "kubectl config view -o json", which merges every file in
// KUBECONFIG (or ~/.kube/config) and prints it with tokens, keys and
// certificates redacted. Each context is a session. Contexts whose user signs
// in through a cloud CLI's exec plugin (aws eks get-token, gke-gcloud-auth-
// plugin, kubelogin, doctl, oci) are linked to that cloud's session, so an
// expired cloud login shows the context as expired too.
func detectKube(ctx context.Context, e Env) ([]Session, []Gap) {
	kubeconfig := e.Kubeconfig
	source := kubeconfig
	if source == "" {
		source = e.Getenv("KUBECONFIG")
	}
	if source == "" {
		source = filepath.Join(e.Home, ".kube", "config")
	}
	anyFile := false
	for _, p := range filepath.SplitList(source) {
		if exists(p) {
			anyFile = true
		}
	}
	if !anyFile {
		return nil, nil
	}
	if _, err := e.LookPath("kubectl"); err != nil {
		return nil, []Gap{{Kubernetes, source, "kubectl is not installed, so kubeconfig contexts were not read"}}
	}
	args := []string{"config", "view", "-o", "json"}
	if kubeconfig != "" {
		args = append([]string{"--kubeconfig", kubeconfig}, args...)
	}
	cmdline := "kubectl " + strings.Join(args, " ")
	b, err := e.Run(ctx, Command{Name: "kubectl", Args: args})
	if err != nil {
		return nil, []Gap{{Kubernetes, cmdline, "failed: " + firstLine(err.Error())}}
	}
	var kc struct {
		Current  string `json:"current-context"`
		Contexts []struct {
			Name    string `json:"name"`
			Context struct {
				Cluster   string `json:"cluster"`
				User      string `json:"user"`
				Namespace string `json:"namespace"`
			} `json:"context"`
		} `json:"contexts"`
		Clusters []struct {
			Name    string `json:"name"`
			Cluster struct {
				Server string `json:"server"`
			} `json:"cluster"`
		} `json:"clusters"`
		Users []struct {
			Name string `json:"name"`
			User struct {
				Exec *struct {
					Command string   `json:"command"`
					Args    []string `json:"args"`
					Env     []struct {
						Name  string `json:"name"`
						Value string `json:"value"`
					} `json:"env"`
				} `json:"exec"`
				AuthProvider *struct {
					Name string `json:"name"`
				} `json:"auth-provider"`
				Token      present `json:"token"`
				TokenFile  present `json:"tokenFile"`
				ClientCert present `json:"client-certificate-data"`
				CertFile   present `json:"client-certificate"`
				Username   present `json:"username"`
			} `json:"user"`
		} `json:"users"`
	}
	if err := json.Unmarshal(b, &kc); err != nil {
		return nil, []Gap{{Kubernetes, cmdline, "output was not JSON"}}
	}
	ev := Evidence{Fact: "session", Source: cmdline, Method: "ran", ReadAt: e.now()}
	servers := map[string]string{}
	for _, c := range kc.Clusters {
		servers[c.Name] = c.Cluster.Server
	}
	var out []Session
	for _, c := range kc.Contexts {
		s := Session{Provider: Kubernetes, Name: c.Name, Account: c.Context.Cluster, Default: c.Name == kc.Current,
			Status: Unverified, Evidence: []Evidence{ev}}
		if h := serverHost(servers[c.Context.Cluster]); h != "" {
			s.Detail = "server " + h
		}
		found := false
		for _, u := range kc.Users {
			if u.Name != c.Context.User {
				continue
			}
			found = true
			usr := u.User
			switch {
			case usr.Exec != nil:
				env := map[string]string{}
				for _, x := range usr.Exec.Env {
					env[x.Name] = x.Value
				}
				s.Via, s.ViaName, s.Account = execVia(usr.Exec.Command, usr.Exec.Args, env, s.Account)
				s.Kind = "exec plugin"
				if s.Via != "" {
					s.Kind += " (" + Info(s.Via).Name + ")"
				}
			case usr.AuthProvider != nil:
				s.Kind = "auth provider " + usr.AuthProvider.Name
			case bool(usr.Token) || bool(usr.TokenFile):
				s.Kind = "token"
			case bool(usr.ClientCert) || bool(usr.CertFile):
				s.Kind = "client certificate"
			case bool(usr.Username):
				s.Kind = "password"
			default:
				s.Kind = "no credentials"
			}
		}
		if !found {
			s.Kind = "no credentials"
			s.Status = Expired
			s.Detail = joinDetail(s.Detail, "user "+c.Context.User+" is missing from kubeconfig")
		}
		if c.Context.Namespace != "" {
			s.Detail = joinDetail(s.Detail, "namespace "+c.Context.Namespace)
		}
		out = append(out, s)
	}
	return out, nil
}

// execVia works out which cloud login an exec plugin uses. Only the flags
// that name a profile, account or cluster are read; other arguments are
// never kept, since some plugins take secrets as flags.
func execVia(command string, args []string, env map[string]string, cluster string) (via, name, account string) {
	base := strings.TrimSuffix(strings.ToLower(filepath.Base(strings.ReplaceAll(command, `\`, "/"))), ".exe")
	flag := func(names ...string) string {
		for i, a := range args {
			for _, n := range names {
				if a == n && i+1 < len(args) {
					return args[i+1]
				}
				if v, ok := strings.CutPrefix(a, n+"="); ok {
					return v
				}
			}
		}
		return ""
	}
	account = cluster
	switch base {
	case "aws", "aws-iam-authenticator":
		via = AWS
		name = flag("--profile")
		if name == "" {
			name = env["AWS_PROFILE"]
		}
		if c := flag("--cluster-name", "-i", "--cluster-id"); c != "" {
			account = c
		}
	case "gke-gcloud-auth-plugin", "gcloud":
		via = GoogleCloud
		name = flag("--account")
	case "kubelogin":
		// Only the azurecli login mode borrows the az session.
		if flag("--login", "-l") == "azurecli" {
			via = Azure
		}
	case "doctl":
		via = DigitalOcean
		name = flag("--context")
	case "oci":
		via = OracleCloud
		name = flag("--profile")
		if c := flag("--cluster-id"); c != "" {
			account = c
		}
	}
	return via, name, account
}

func serverHost(server string) string {
	u, err := url.Parse(server)
	if err != nil {
		return ""
	}
	return u.Host
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	return s
}
