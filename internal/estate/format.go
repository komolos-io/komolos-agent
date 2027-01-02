package estate

import (
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Bytes is n in binary units, as disks and Kubernetes count: 42.1 GiB.
func Bytes(n int64) string {
	if n < 0 {
		return "?"
	}
	units := []string{"B", "KiB", "MiB", "GiB", "TiB", "PiB"}
	f, i := float64(n), 0
	for f >= 1024 && i < len(units)-1 {
		f /= 1024
		i++
	}
	switch {
	case i == 0:
		return fmt.Sprintf("%d B", n)
	case f >= 100 || f == math.Trunc(f):
		return fmt.Sprintf("%.0f %s", f, units[i])
	case f >= 10:
		return fmt.Sprintf("%.1f %s", f, units[i])
	}
	return fmt.Sprintf("%.2f %s", f, units[i])
}

// Age is a duration as people say it: 40 s, 12 min, 5 h, 14 d.
func Age(d time.Duration) string {
	switch {
	case d < 0:
		return "just now"
	case d < time.Minute:
		return fmt.Sprintf("%d s", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%d min", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d h", int(d.Hours()))
	}
	return fmt.Sprintf("%d d", int(d.Hours()/24))
}

// Cores is a CPU amount: 250m, 1.5 cores.
func Cores(c float64) string {
	if c < 1 {
		return fmt.Sprintf("%.0fm", c*1000)
	}
	if c == math.Trunc(c) {
		return fmt.Sprintf("%.0f cores", c)
	}
	return fmt.Sprintf("%.1f cores", c)
}

// quantity reads a Kubernetes quantity: 100Gi, 500m, 2, 1.5, 512M, 1e9.
// It returns bytes for memory and storage, and cores for CPU.
func quantity(s string) (float64, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	mult := map[string]float64{
		"Ki": 1 << 10, "Mi": 1 << 20, "Gi": 1 << 30, "Ti": 1 << 40, "Pi": 1 << 50, "Ei": 1 << 60,
		"n": 1e-9, "u": 1e-6, "m": 1e-3, "k": 1e3, "K": 1e3, "M": 1e6, "G": 1e9, "T": 1e12, "P": 1e15, "E": 1e18,
	}
	for _, suf := range []string{"Ki", "Mi", "Gi", "Ti", "Pi", "Ei", "n", "u", "m", "k", "K", "M", "G", "T", "P", "E"} {
		if num, ok := strings.CutSuffix(s, suf); ok {
			f, err := strconv.ParseFloat(num, 64)
			if err != nil {
				return 0, false
			}
			return f * mult[suf], true
		}
	}
	f, err := strconv.ParseFloat(s, 64)
	return f, err == nil
}

var (
	versionRe = regexp.MustCompile(`(\d+(?:\.\d+){0,2})`)
	spiloRe   = regexp.MustCompile(`spilo-(\d+)`)
)

// imageVersion is the engine version an image's name or tag says:
// postgres:16.2-bookworm gives 16.2, bitnami/postgresql:15.4.0-debian-11
// gives 15.4.0, spilo-16:3.2 gives 16. Empty when it says nothing.
func imageVersion(ref string) string {
	ref, _, _ = strings.Cut(ref, "@")
	repo, tag := ref, ""
	if i := strings.LastIndex(ref, ":"); i > strings.LastIndex(ref, "/") {
		repo, tag = ref[:i], ref[i+1:]
	}
	if m := spiloRe.FindStringSubmatch(repo); m != nil {
		return m[1]
	}
	if tag == "" || tag == "latest" {
		return ""
	}
	// ubi8-16.2-0 (Crunchy) has the version after the base image.
	for _, pre := range []string{"ubi8-", "ubi9-"} {
		tag = strings.TrimPrefix(tag, pre)
	}
	if m := versionRe.FindString(tag); m != "" && strings.Index(tag, m) <= 1 {
		return m
	}
	return ""
}

// pct is a share as a percentage, no decimals below 10.
func pct(f float64) string {
	if f < 10 {
		return fmt.Sprintf("%.1f%%", f)
	}
	return fmt.Sprintf("%.0f%%", f)
}

// decodeB64 reads a Kubernetes secret value.
func decodeB64(s string) (string, error) {
	if s == "" {
		return "", errors.New("the secret has no such key")
	}
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return "", errors.New("the secret's value could not be read")
	}
	return string(b), nil
}
