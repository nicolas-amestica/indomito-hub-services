// Package dynamolocal constructs a DynamoDB client restricted to an explicit loopback endpoint.
package dynamolocal

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
)

var errEndpoint = errors.New("invalid local DynamoDB endpoint")

// NewClient uses fixture credentials and restricts every connection to endpoint.
func NewClient(endpoint string) (*dynamodb.Client, error) {
	target, err := url.Parse(endpoint)
	if err != nil || target.Scheme != "http" || target.User != nil ||
		(target.EscapedPath() != "" && target.EscapedPath() != "/") ||
		target.RawQuery != "" || target.ForceQuery || target.Fragment != "" {
		return nil, errEndpoint
	}
	addr, err := netip.ParseAddr(target.Hostname())
	port, portErr := strconv.ParseUint(target.Port(), 10, 16)
	if err != nil || !addr.IsLoopback() || addr.Zone() != "" || portErr != nil || port == 0 {
		return nil, errEndpoint
	}
	dialer := &net.Dialer{Timeout: 2 * time.Second}
	return dynamodb.New(dynamodb.Options{
		Region: "us-east-1", BaseEndpoint: aws.String(endpoint),
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: "local", SecretAccessKey: "local", Source: "DynamoDB Local"}, nil
		}),
		HTTPClient: &http.Client{
			Transport: &http.Transport{DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				if address != target.Host {
					return nil, errEndpoint
				}
				return dialer.DialContext(ctx, network, address)
			}},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}), nil
}
