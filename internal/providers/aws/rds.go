package awsinv

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/smithy-go"

	"github.com/komolos-io/komolos-agent/internal/dbdetect"
	"github.com/komolos-io/komolos-agent/internal/inventory"
)

// RDS is called directly over its Query API (a SigV4-signed form POST that
// answers in XML) rather than through the service/rds SDK package. The signer
// and credentials come from the core SDK module the collector already uses,
// so reading RDS adds no dependency. Only read-only Describe actions are made,
// through callRDS, which the IAM policy test reads to keep
// aws-iam-policy.json in step with the code.

const rdsAPIVersion = "2014-10-31"

// rdsEndpoint is the regional RDS endpoint, or the test endpoint.
func rdsEndpoint(cfg aws.Config) string {
	if cfg.BaseEndpoint != nil && *cfg.BaseEndpoint != "" {
		return *cfg.BaseEndpoint
	}
	host := "rds." + cfg.Region + ".amazonaws.com"
	if strings.HasPrefix(cfg.Region, "cn-") {
		host += ".cn"
	}
	return "https://" + host
}

// callRDS makes one signed RDS Query API call and returns the response body.
// An RDS error response becomes a smithy.APIError, so gapFrom records its code
// (for example AccessDenied) like any SDK error.
func callRDS(ctx context.Context, cfg aws.Config, action string, params url.Values) ([]byte, error) {
	form := url.Values{"Action": {action}, "Version": {rdsAPIVersion}}
	for k, v := range params {
		form[k] = v
	}
	body := form.Encode()
	sum := sha256.Sum256([]byte(body))
	payloadHash := hex.EncodeToString(sum[:])

	if cfg.Credentials == nil {
		return nil, fmt.Errorf("rds %s: no AWS credentials", action)
	}
	creds, err := cfg.Credentials.Retrieve(ctx)
	if err != nil {
		return nil, fmt.Errorf("rds %s: credentials: %w", action, err)
	}
	client := cfg.HTTPClient
	if client == nil {
		client = http.DefaultClient
	}

	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Duration(attempt*attempt) * 500 * time.Millisecond):
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, rdsEndpoint(cfg)+"/", strings.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
		if err := v4.NewSigner().SignHTTP(ctx, creds, req, payloadHash, "rds", cfg.Region, time.Now().UTC()); err != nil {
			return nil, fmt.Errorf("rds %s: sign: %w", action, err)
		}
		resp, err := client.Do(req)
		if err != nil {
			lastErr = fmt.Errorf("rds %s: %w", action, err)
			continue
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
		resp.Body.Close()
		if err != nil {
			lastErr = fmt.Errorf("rds %s: read response: %w", action, err)
			continue
		}
		if resp.StatusCode == http.StatusOK {
			return data, nil
		}
		apiErr := parseRDSError(resp.StatusCode, data)
		lastErr = apiErr
		if resp.StatusCode < 500 && apiErr.Code != "Throttling" && apiErr.Code != "ThrottlingException" {
			return nil, apiErr // denied or invalid: retrying will not help
		}
	}
	return nil, lastErr
}

func parseRDSError(status int, data []byte) *smithy.GenericAPIError {
	var e struct {
		Error struct {
			Code    string `xml:"Code"`
			Message string `xml:"Message"`
		} `xml:"Error"`
	}
	if xml.Unmarshal(data, &e) != nil || e.Error.Code == "" {
		return &smithy.GenericAPIError{Code: fmt.Sprintf("HTTP%d", status), Message: http.StatusText(status)}
	}
	return &smithy.GenericAPIError{Code: e.Error.Code, Message: e.Error.Message}
}

type rdsInstance struct {
	ID                  string `xml:"DBInstanceIdentifier"`
	Engine              string `xml:"Engine"`
	EngineVersion       string `xml:"EngineVersion"`
	Class               string `xml:"DBInstanceClass"`
	Status              string `xml:"DBInstanceStatus"`
	AllocatedStorage    int32  `xml:"AllocatedStorage"`
	StorageType         string `xml:"StorageType"`
	MultiAZ             bool   `xml:"MultiAZ"`
	ClusterID           string `xml:"DBClusterIdentifier"`
	ReplicaOf           string `xml:"ReadReplicaSourceDBInstanceIdentifier"`
	Port                int32  `xml:"Endpoint>Port"`
	VPCID               string `xml:"DBSubnetGroup>VpcId"`
	PubliclyAccessible  bool   `xml:"PubliclyAccessible"`
	Encrypted           bool   `xml:"StorageEncrypted"`
	BackupRetentionDays int32  `xml:"BackupRetentionPeriod"`
	ParameterGroups     []struct {
		Name string `xml:"DBParameterGroupName"`
	} `xml:"DBParameterGroups>DBParameterGroup"`
}

// collectDatabases lists RDS and Aurora instances in one region. It reads
// configuration only; no database is connected to.
func collectDatabases(ctx context.Context, cfg aws.Config, out *[]inventory.ManagedDatabase) error {
	marker := ""
	for page := 0; page < 1000; page++ {
		params := url.Values{"MaxRecords": {"100"}}
		if marker != "" {
			params.Set("Marker", marker)
		}
		data, err := callRDS(ctx, cfg, "DescribeDBInstances", params)
		if err != nil {
			return err
		}
		var resp struct {
			Instances []rdsInstance `xml:"DescribeDBInstancesResult>DBInstances>DBInstance"`
			Marker    string        `xml:"DescribeDBInstancesResult>Marker"`
		}
		if err := xml.Unmarshal(data, &resp); err != nil {
			return fmt.Errorf("rds DescribeDBInstances: parse response: %w", err)
		}
		for _, in := range resp.Instances {
			d := inventory.ManagedDatabase{
				ID: in.ID, Engine: dbdetect.RDSEngine(in.Engine), RDSEngine: in.Engine,
				Version: in.EngineVersion, Class: in.Class, Status: in.Status,
				AllocatedGiB: in.AllocatedStorage, StorageType: in.StorageType, MultiAZ: in.MultiAZ,
				ClusterID: in.ClusterID, ReplicaOf: in.ReplicaOf, Port: in.Port, VPCID: in.VPCID,
				PubliclyAccessible: in.PubliclyAccessible, Encrypted: in.Encrypted,
				BackupRetentionDays: in.BackupRetentionDays,
			}
			for _, pg := range in.ParameterGroups {
				d.ParameterGroups = append(d.ParameterGroups, pg.Name)
			}
			*out = append(*out, d)
		}
		if resp.Marker == "" {
			return nil
		}
		marker = resp.Marker
	}
	return fmt.Errorf("rds DescribeDBInstances: too many pages")
}
