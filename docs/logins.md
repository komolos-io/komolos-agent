# How it reads logins

It borrows the sessions already on the machine and stores nothing:

- **It reads the CLIs' own files and never writes to them.** It reads only the
  facts it shows: profile, subscription, configuration and context names,
  account IDs, regions, and expiry times. Where a file also holds a token or
  key, it notes only that one is there. No credential is printed, written to
  the JSON or kept in memory past the read; a test checks this.
- **By default it makes no network calls.** The only program it runs is
  `kubectl config view -o json`, which prints the kubeconfig with credentials
  redacted. Every session records its evidence: the file or command it came
  from, how it was read, and the file's age.
- **`--check` asks each provider.** It runs one read-only call per session
  through the provider's CLI (`aws sts get-caller-identity`,
  `az account get-access-token`, `gcloud auth print-access-token`,
  `oci session validate` or `oci os ns get`, `doctl account get`,
  `hcloud location list`, `kubectl version`). Where the only proof of a
  working login is a token, the token goes straight to the null device and is
  never read.

| Provider | What it reads | Expiry known without `--check` |
| --- | --- | --- |
| AWS | `~/.aws/config`, `~/.aws/credentials` (or `AWS_CONFIG_FILE`, `AWS_SHARED_CREDENTIALS_FILE`), the SSO token cache's expiry, `AWS_ACCESS_KEY_ID` | SSO profiles, temporary keys that record an expiry |
| Azure | `~/.azure/azureProfile.json` (or `AZURE_CONFIG_DIR`), the account list in `msal_token_cache.json` | Signed-out users |
| Google Cloud | gcloud configurations, the accounts under `legacy_credentials`, application default credentials | Signed-out accounts |
| Oracle Cloud | `~/.oci/config` (or `OCI_CLI_CONFIG_FILE`), the expiry claim of a session token | Session tokens |
| DigitalOcean | doctl's `config.yaml`, `DIGITALOCEAN_ACCESS_TOKEN` | Contexts with no token |
| Hetzner Cloud | hcloud's `cli.toml` (or `HCLOUD_CONFIG`), `HCLOUD_TOKEN` | Contexts with no token |
| Kubernetes | `kubectl config view -o json` | Contexts whose exec plugin signs in through an expired cloud login |

A session shows as active (confirmed, or holding an expiry still in the
future), not checked (configured; only the provider can say if it still
works), expired (sign in again) or could not check (`--check` could not reach
the provider or cluster).
