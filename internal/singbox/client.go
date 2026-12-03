package singbox

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strconv"
	"time"

	pb "github.com/haoqianwei/sing-box-monitor/internal/singbox/pb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/types/known/emptypb"
)

// Client reads the native daemon API on a loopback listener.
type Client struct {
	connection *grpc.ClientConn
	api        pb.StartedServiceClient
	secret     string
}

func Dial(address, secret string) (*Client, error) {
	target, err := loopback(address)
	if err != nil {
		return nil, err
	}
	retry := backoff.DefaultConfig
	retry.MaxDelay = 30 * time.Second
	connection, err := grpc.NewClient("passthrough:///"+target,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithNoProxy(),
		grpc.WithConnectParams(grpc.ConnectParams{Backoff: retry, MinConnectTimeout: 5 * time.Second}),
	)
	if err != nil {
		return nil, err
	}
	return &Client{connection: connection, api: pb.NewStartedServiceClient(connection), secret: secret}, nil
}

func loopback(address string) (string, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return "", errors.New("sing-box API address must be a loopback host and port")
	}
	if host == "localhost" {
		host = "127.0.0.1"
	}
	ip, err := netip.ParseAddr(host)
	portNumber, portErr := strconv.ParseUint(port, 10, 16)
	if err != nil || !ip.Unmap().IsLoopback() || ip.Zone() != "" || portErr != nil || portNumber == 0 {
		return "", errors.New("sing-box API address must be a loopback host and port")
	}
	return net.JoinHostPort(ip.Unmap().String(), strconv.FormatUint(portNumber, 10)), nil
}

func (c *Client) Close() error {
	return c.connection.Close()
}

func (c *Client) auth(ctx context.Context) context.Context {
	if c.secret == "" {
		return ctx
	}
	return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+c.secret)
}

func (c *Client) Connections(ctx context.Context) (grpc.ServerStreamingClient[pb.ConnectionEvents], error) {
	return c.api.SubscribeConnections(c.auth(ctx), &pb.SubscribeConnectionsRequest{Interval: int64(5 * time.Second)})
}

func (c *Client) Status(ctx context.Context) (grpc.ServerStreamingClient[pb.Status], error) {
	return c.api.SubscribeStatus(c.auth(ctx), &pb.SubscribeStatusRequest{Interval: int64(5 * time.Second)})
}

// Probe verifies that a listener accepts the credentials and serves connection snapshots.
func Probe(ctx context.Context, address, secret string) error {
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	client, err := Dial(address, secret)
	if err != nil {
		return err
	}
	defer client.Close()
	if _, err := client.api.GetVersion(client.auth(ctx), &emptypb.Empty{}, grpc.WaitForReady(true)); err != nil {
		return err
	}
	stream, err := client.Connections(ctx)
	if err != nil {
		return err
	}
	_, err = stream.Recv()
	return err
}
