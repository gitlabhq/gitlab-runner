//go:build !integration

package service

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net"
	"testing"
	"time"

	smpb "cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
	"google.golang.org/api/option"
	"google.golang.org/api/sts/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/stats"

	"gitlab.com/gitlab-org/gitlab-runner/common"
	"gitlab.com/gitlab-org/gitlab-runner/common/spec"
	"gitlab.com/gitlab-org/gitlab-runner/helpers/certificate"
)

type fakeSecretManagerServer struct {
	smpb.UnimplementedSecretManagerServiceServer
	resp *smpb.AccessSecretVersionResponse
}

func (f *fakeSecretManagerServer) AccessSecretVersion(
	_ context.Context,
	_ *smpb.AccessSecretVersionRequest,
) (*smpb.AccessSecretVersionResponse, error) {
	return f.resp, nil
}

type connTrackingStatsHandler struct {
	connEnded chan struct{}
}

func (h *connTrackingStatsHandler) TagRPC(ctx context.Context, _ *stats.RPCTagInfo) context.Context {
	return ctx
}

func (h *connTrackingStatsHandler) HandleRPC(_ context.Context, _ stats.RPCStats) {}

func (h *connTrackingStatsHandler) TagConn(ctx context.Context, _ *stats.ConnTagInfo) context.Context {
	return ctx
}

func (h *connTrackingStatsHandler) HandleConn(_ context.Context, s stats.ConnStats) {
	if _, ok := s.(*stats.ConnEnd); ok {
		select {
		case h.connEnded <- struct{}{}:
		default:
		}
	}
}

func TestAccessClosesGRPCClient(t *testing.T) {
	gen := certificate.X509Generator{}
	serverCert, certPEM, err := gen.Generate("127.0.0.1")
	require.NoError(t, err)

	rootPool := x509.NewCertPool()
	require.True(t, rootPool.AppendCertsFromPEM(certPEM))

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer lis.Close()

	tracker := &connTrackingStatsHandler{connEnded: make(chan struct{}, 1)}
	stubData := []byte("secret-value")
	srv := grpc.NewServer(
		grpc.Creds(credentials.NewServerTLSFromCert(&serverCert)),
		grpc.StatsHandler(tracker),
	)
	smpb.RegisterSecretManagerServiceServer(srv, &fakeSecretManagerServer{
		resp: &smpb.AccessSecretVersionResponse{
			Name: "projects/1234/secrets/my-secret/versions/latest",
			Payload: &smpb.SecretPayload{
				Data:       stubData,
				DataCrc32C: calculateCrc32C(stubData),
			},
		},
	})
	go func() { _ = srv.Serve(lis) }()
	defer srv.Stop()

	clientCreds := credentials.NewTLS(&tls.Config{
		RootCAs:    rootPool,
		ServerName: "127.0.0.1",
		MinVersion: tls.VersionTLS12,
	})

	secret := &spec.GCPSecretManagerSecret{
		Name:    "my-secret",
		Version: "latest",
		Server: spec.GCPSecretManagerServer{
			ProjectNumber: "1234",
		},
	}
	tokenSource := oauth2.StaticTokenSource(&oauth2.Token{
		AccessToken: "test-token",
		TokenType:   "Bearer",
	})

	resp, err := accessWithOptions(
		t.Context(),
		secret,
		tokenSource,
		option.WithEndpoint(lis.Addr().String()),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(clientCreds)),
	)
	require.NoError(t, err)
	require.NotNil(t, resp)
	assert.Equal(t, stubData, resp.GetPayload().GetData())

	select {
	case <-tracker.connEnded:
	case <-time.After(2 * time.Second):
		t.Fatal("expected gRPC client connection to be closed when accessWithOptions returned")
	}
}

func TestValidChecksum(t *testing.T) {
	emptyCRC := int64(0)
	wrongCRC := int64(12345)
	sample := []byte("my-secret-data")

	tests := map[string]struct {
		payload *smpb.SecretPayload
		want    bool
	}{
		"nil payload": {
			payload: nil,
			want:    false,
		},
		"nil DataCrc32C fails closed": {
			payload: &smpb.SecretPayload{Data: sample, DataCrc32C: nil},
			want:    false,
		},
		"empty secret with zero checksum": {
			payload: &smpb.SecretPayload{Data: []byte(""), DataCrc32C: &emptyCRC},
			want:    true,
		},
		"matching checksum": {
			payload: &smpb.SecretPayload{Data: sample, DataCrc32C: calculateCrc32C(sample)},
			want:    true,
		},
		"mismatched checksum": {
			payload: &smpb.SecretPayload{Data: sample, DataCrc32C: &wrongCRC},
			want:    false,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, validChecksum(tc.payload))
		})
	}
}

func TestClient_GetSecret_NilResponseAndChecksum(t *testing.T) {
	secret := &spec.GCPSecretManagerSecret{
		Name:    "my-secret",
		Version: "latest",
	}
	stubToken := &sts.GoogleIdentityStsV1ExchangeTokenResponse{
		AccessToken: "access-token",
		TokenType:   "Bearer",
	}

	t.Run("nil response returns ErrSecretNotFound", func(t *testing.T) {
		c := Client{
			getToken: func(context.Context, *spec.GCPSecretManagerSecret) (*sts.GoogleIdentityStsV1ExchangeTokenResponse, error) {
				return stubToken, nil
			},
			accessSecret: func(context.Context, *spec.GCPSecretManagerSecret, oauth2.TokenSource) (*smpb.AccessSecretVersionResponse, error) {
				return nil, nil
			},
		}

		val, err := c.GetSecret(t.Context(), secret)
		assert.Empty(t, val)
		assert.ErrorIs(t, err, common.ErrSecretNotFound)
	})

	t.Run("nil DataCrc32C returns data corruption error without panic", func(t *testing.T) {
		c := Client{
			getToken: func(context.Context, *spec.GCPSecretManagerSecret) (*sts.GoogleIdentityStsV1ExchangeTokenResponse, error) {
				return stubToken, nil
			},
			accessSecret: func(context.Context, *spec.GCPSecretManagerSecret, oauth2.TokenSource) (*smpb.AccessSecretVersionResponse, error) {
				return &smpb.AccessSecretVersionResponse{
					Payload: &smpb.SecretPayload{
						Data:       []byte("secret-without-crc"),
						DataCrc32C: nil,
					},
				}, nil
			},
		}

		val, err := c.GetSecret(t.Context(), secret)
		assert.Empty(t, val)
		assert.ErrorContains(t, err, "data corruption detected")
	})
}
