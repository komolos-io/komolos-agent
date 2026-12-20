// Package inventory defines the provider-neutral document komolos-agent writes.
//
// The document holds configuration metadata only: no secrets, no file contents,
// no application data, no environment variables. It stays on the machine that
// wrote it. Anything the collector could not read is listed as a Gap and
// reported as unknown, never guessed.
package inventory

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

// SchemaVersion is bumped whenever a field is added, removed or changes meaning.
const SchemaVersion = "0.4"

// MaxBytes is the largest document the collector writes or reads back.
const MaxBytes = 10 << 20

type Inventory struct {
	SchemaVersion    string    `json:"schema_version"`
	CollectorVersion string    `json:"collector_version"`
	Provider         string    `json:"provider"` // "ssh"
	CollectedAt      time.Time `json:"collected_at"`
	Hosts            []Host    `json:"hosts,omitempty"`
	Gaps             []Gap     `json:"gaps"`
}

// Gap records an area that could not be collected (usually a missing permission
// or a tool that is not installed). Code is a short machine-readable reason.
type Gap struct {
	Scope string `json:"scope"` // e.g. "host:10.0.0.5"
	Area  string `json:"area"`
	Code  string `json:"code"`
}

// ---------- SSH hosts ----------

type Host struct {
	Address        string           `json:"address"`
	WrapperVersion string           `json:"wrapper_version"`
	Hostname       string           `json:"hostname,omitempty"`
	OS             OSInfo           `json:"os"`
	CPUs           int              `json:"cpus,omitempty"`
	MemoryBytes    int64            `json:"memory_bytes,omitempty"`
	Virtualization string           `json:"virtualization,omitempty"`
	Vendor         string           `json:"vendor,omitempty"`
	Product        string           `json:"product,omitempty"`
	Packages       []Package        `json:"packages"`
	Listeners      []Listener       `json:"listeners"`
	Connections    []PeerCount      `json:"connections"`
	Processes      []ProcessSummary `json:"processes"`
	Services       []string         `json:"services"`
	Mounts         []Mount          `json:"mounts"`
	Disks          []Disk           `json:"disks"`
	Containers     []Container      `json:"containers"`
	Databases      []Database       `json:"databases"`
}

type OSInfo struct {
	ID         string `json:"id,omitempty"`
	VersionID  string `json:"version_id,omitempty"`
	PrettyName string `json:"pretty_name,omitempty"`
	Kernel     string `json:"kernel,omitempty"`
	Arch       string `json:"arch,omitempty"`
}

type Package struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// Listener is a listening socket. Process is empty when the discovery account
// cannot see who owns the socket (it is not root): unknown, not guessed.
type Listener struct {
	Protocol string `json:"protocol"`
	Address  string `json:"address"`
	Port     int    `json:"port"`
	Process  string `json:"process,omitempty"`
}

// PeerCount aggregates established TCP connections by remote endpoint, which is
// the evidence for "this host talks to that one".
type PeerCount struct {
	Peer  string `json:"peer"`
	Port  int    `json:"port"`
	Count int    `json:"count"`
}

// ProcessSummary counts processes by name (comm) and user. Command lines are
// never collected because they can contain secrets.
type ProcessSummary struct {
	Name  string `json:"name"`
	User  string `json:"user"`
	Count int    `json:"count"`
}

type Mount struct {
	Source     string `json:"source"`
	FSType     string `json:"fs_type"`
	SizeBytes  int64  `json:"size_bytes"`
	UsedBytes  int64  `json:"used_bytes"`
	MountPoint string `json:"mount_point"`
}

type Disk struct {
	Name       string `json:"name"`
	SizeBytes  int64  `json:"size_bytes"`
	Type       string `json:"type"`
	Rotational bool   `json:"rotational"`
}

type Container struct {
	ID    string `json:"id"`
	Image string `json:"image"`
	Name  string `json:"name"`
	Ports string `json:"ports,omitempty"`
}

// Database is a database engine found on a host from evidence the collector
// already has (processes, packages, running services, listening ports,
// container images). No database is connected to. Evidence lists what the
// finding rests on, for example "process:postgres" or "port:5432".
type Database struct {
	Engine     string   `json:"engine"`  // postgresql, mysql, mariadb, oracle, sqlserver, mongodb
	Status     string   `json:"status"`  // running, installed, port_only (owner of the port unknown)
	Runtime    string   `json:"runtime"` // host or container
	Container  string   `json:"container,omitempty"`
	Version    string   `json:"version,omitempty"` // package version or image tag; empty when unknown
	Ports      []int    `json:"ports,omitempty"`
	DataMounts []string `json:"data_mounts,omitempty"` // mount points dedicated to the engine's data
	Evidence   []string `json:"evidence"`
}

// ---------- reading, writing, checking ----------

// Validate checks the fields every reader relies on.
func (inv *Inventory) Validate() error {
	if inv.SchemaVersion != SchemaVersion {
		return fmt.Errorf("schema_version %q is not supported (want %q)", inv.SchemaVersion, SchemaVersion)
	}
	switch inv.Provider {
	case "ssh":
		if len(inv.Hosts) == 0 && len(inv.Gaps) == 0 {
			return errors.New("provider is ssh but no hosts or gaps were recorded")
		}
	default:
		return fmt.Errorf("unknown provider %q", inv.Provider)
	}
	if inv.CollectedAt.IsZero() {
		return errors.New("collected_at is missing")
	}
	return nil
}

// Marshal returns the indented document, ending in a newline.
func Marshal(inv *Inventory) ([]byte, error) {
	b, err := json.MarshalIndent(inv, "", "  ")
	if err != nil {
		return nil, err
	}
	b = append(b, '\n')
	if len(b) > MaxBytes {
		return nil, fmt.Errorf("inventory is %d bytes, over the %d byte limit", len(b), MaxBytes)
	}
	return b, nil
}

// WriteFile writes the document atomically with owner-only permissions.
func WriteFile(path string, inv *Inventory) error {
	b, err := Marshal(inv)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".inventory-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// Decode parses and validates a document, rejecting unknown fields so a
// tampered or newer file is not silently accepted.
func Decode(b []byte) (*Inventory, error) {
	if len(b) > MaxBytes {
		return nil, fmt.Errorf("inventory is over the %d byte limit", MaxBytes)
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var inv Inventory
	if err := dec.Decode(&inv); err != nil {
		return nil, fmt.Errorf("parse inventory: %w", err)
	}
	if dec.More() {
		return nil, errors.New("parse inventory: trailing data after the document")
	}
	if err := inv.Validate(); err != nil {
		return nil, err
	}
	return &inv, nil
}

// Summary writes a short human-readable overview.
func Summary(w io.Writer, inv *Inventory) {
	fmt.Fprintf(w, "provider:     %s\n", inv.Provider)
	fmt.Fprintf(w, "collected at: %s\n", inv.CollectedAt.Format(time.RFC3339))
	for _, h := range inv.Hosts {
		fmt.Fprintf(w, "  host %-20s %s, listeners=%d services=%d packages=%d containers=%d databases=%d\n",
			h.Address, h.OS.PrettyName, len(h.Listeners), len(h.Services), len(h.Packages), len(h.Containers), len(h.Databases))
	}
	if len(inv.Gaps) == 0 {
		fmt.Fprintln(w, "gaps:         none")
		return
	}
	fmt.Fprintf(w, "gaps:         %d (reported as unknown, not guessed)\n", len(inv.Gaps))
	for _, g := range inv.Gaps {
		fmt.Fprintf(w, "  %s %s: %s\n", g.Scope, g.Area, g.Code)
	}
}
