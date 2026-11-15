package contracts_test

import (
	"context"
	"errors"
	"net"
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/franco-grobler/streamy-backend/pkg/contracts/analytics"
	"github.com/franco-grobler/streamy-backend/pkg/contracts/auth"
	"github.com/franco-grobler/streamy-backend/pkg/contracts/comments"
	"github.com/franco-grobler/streamy-backend/pkg/contracts/engagement"
	"github.com/franco-grobler/streamy-backend/pkg/contracts/notifications"
	"github.com/franco-grobler/streamy-backend/pkg/contracts/playlists"
	"github.com/franco-grobler/streamy-backend/pkg/contracts/recommendations"
	"github.com/franco-grobler/streamy-backend/pkg/contracts/search"
	"github.com/franco-grobler/streamy-backend/pkg/contracts/transcode"
	"github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	"github.com/franco-grobler/streamy-backend/pkg/contracts/video"
)

// adapters is every contract that has a Port: its generated client, and its
// generated server registration. playback and feed provide no port.
type adapters struct {
	client   func(grpc.ClientConnInterface) any
	register func(grpc.ServiceRegistrar, any)
}

var everyAdapter = map[string]adapters{
	"analytics": {
		func(c grpc.ClientConnInterface) any { return analytics.NewClient(c) },
		func(s grpc.ServiceRegistrar, p any) { analytics.Register(s, p.(analytics.Port)) },
	},
	"auth": {
		func(c grpc.ClientConnInterface) any { return auth.NewClient(c) },
		func(s grpc.ServiceRegistrar, p any) { auth.Register(s, p.(auth.Port)) },
	},
	"comments": {
		func(c grpc.ClientConnInterface) any { return comments.NewClient(c) },
		func(s grpc.ServiceRegistrar, p any) { comments.Register(s, p.(comments.Port)) },
	},
	"engagement": {
		func(c grpc.ClientConnInterface) any { return engagement.NewClient(c) },
		func(s grpc.ServiceRegistrar, p any) { engagement.Register(s, p.(engagement.Port)) },
	},
	"notifications": {
		func(c grpc.ClientConnInterface) any { return notifications.NewClient(c) },
		func(s grpc.ServiceRegistrar, p any) {
			notifications.Register(s, p.(notifications.Port))
		},
	},
	"playlists": {
		func(c grpc.ClientConnInterface) any { return playlists.NewClient(c) },
		func(s grpc.ServiceRegistrar, p any) { playlists.Register(s, p.(playlists.Port)) },
	},
	"recommendations": {
		func(c grpc.ClientConnInterface) any { return recommendations.NewClient(c) },
		func(s grpc.ServiceRegistrar, p any) {
			recommendations.Register(s, p.(recommendations.Port))
		},
	},
	"search": {
		func(c grpc.ClientConnInterface) any { return search.NewClient(c) },
		func(s grpc.ServiceRegistrar, p any) { search.Register(s, p.(search.Port)) },
	},
	"transcode": {
		func(c grpc.ClientConnInterface) any { return transcode.NewClient(c) },
		func(s grpc.ServiceRegistrar, p any) { transcode.Register(s, p.(transcode.Port)) },
	},
	"users": {
		func(c grpc.ClientConnInterface) any { return users.NewClient(c) },
		func(s grpc.ServiceRegistrar, p any) { users.Register(s, p.(users.Port)) },
	},
	"video": {
		func(c grpc.ClientConnInterface) any { return video.NewClient(c) },
		func(s grpc.ServiceRegistrar, p any) { video.Register(s, p.(video.Port)) },
	},
}

// serve starts a gRPC server over an in-memory listener and returns a
// connection to it.
func serve(t *testing.T, opts []grpc.ServerOption, register func(*grpc.Server)) *grpc.ClientConn {
	t.Helper()

	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer(opts...)
	if register != nil {
		register(srv)
	}
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	return conn
}

// echo answers every call, whatever its service, with an error naming the
// method that reached it.
func echo(_ any, stream grpc.ServerStream) error {
	method, _ := grpc.MethodFromServerStream(stream)
	return status.Error(codes.FailedPrecondition, method)
}

// Every Port method, called on the generated client, must reach the RPC of
// the same name, and the generated server must forward each RPC to the Port
// method of the same name. The chain client -> server(NewClient(echo)) ->
// echo proves both: a crossed wire in either adapter names the wrong method.
func TestAdaptersForwardEveryMethod(t *testing.T) {
	for name, a := range everyAdapter {
		t.Run(name, func(t *testing.T) {
			echoConn := serve(t, []grpc.ServerOption{grpc.UnknownServiceHandler(echo)}, nil)
			forwarder := a.client(echoConn)
			conn := serve(t, nil, func(s *grpc.Server) { a.register(s, forwarder) })

			client := reflect.ValueOf(a.client(conn))
			methods := 0
			for i := range client.NumMethod() {
				m := client.Type().Method(i)
				req := reflect.New(client.Method(i).Type().In(1).Elem())
				out := client.Method(i).Call([]reflect.Value{
					reflect.ValueOf(t.Context()), req,
				})

				err, _ := out[1].Interface().(error)
				require.Error(t, err, m.Name)
				assert.Equal(t, codes.FailedPrecondition, status.Code(err), m.Name)
				assert.Regexp(t, `^/streamy\.`+name+`\.\w+Service/`+m.Name+`$`,
					status.Convert(err).Message())
				methods++
			}
			assert.Positive(t, methods)
		})
	}
}

// fakeUsers is a users Port whose answers the tests choose.
type fakeUsers struct {
	users.Port

	channels func(context.Context, *users.GetChannelsRequest) (*users.GetChannelsResponse, error)
}

func (f fakeUsers) GetChannels(
	ctx context.Context,
	req *users.GetChannelsRequest,
) (*users.GetChannelsResponse, error) {
	return f.channels(ctx, req)
}

func usersOver(t *testing.T, f fakeUsers) users.Port {
	t.Helper()

	conn := serve(t, nil, func(s *grpc.Server) { users.Register(s, f) })

	return users.NewClient(conn)
}

func TestClientReturnsTheServersAnswer(t *testing.T) {
	ids := []string{"0190d8a6-7d1c-7cc3-8e0a-1a2b3c4d5e6f"}
	port := usersOver(t, fakeUsers{
		channels: func(_ context.Context, req *users.GetChannelsRequest) (*users.GetChannelsResponse, error) {
			return &users.GetChannelsResponse{Channels: map[string]*users.Channel{
				req.GetChannelIds()[0]: {Id: req.GetChannelIds()[0], Title: "A channel"},
			}}, nil
		},
	})

	res, err := port.GetChannels(t.Context(), &users.GetChannelsRequest{ChannelIds: ids})

	require.NoError(t, err)
	require.Contains(t, res.GetChannels(), ids[0])
	assert.Equal(t, "A channel", res.GetChannels()[ids[0]].GetTitle())
}

// Port errors are status errors in both builds, so a caller branching on the
// code must read the same code across the wire.
func TestClientKeepsTheStatusCode(t *testing.T) {
	port := usersOver(t, fakeUsers{
		channels: func(context.Context, *users.GetChannelsRequest) (*users.GetChannelsResponse, error) {
			return nil, status.Error(codes.NotFound, "no such channel")
		},
	})

	_, err := port.GetChannels(t.Context(), &users.GetChannelsRequest{})

	assert.Equal(t, codes.NotFound, status.Code(err))
	assert.Equal(t, "no such channel", status.Convert(err).Message())
}

// A plain error reads as Unknown to status.Code in the monolith, and must read
// the same over gRPC.
func TestClientReportsAPlainErrorAsUnknown(t *testing.T) {
	port := usersOver(t, fakeUsers{
		channels: func(context.Context, *users.GetChannelsRequest) (*users.GetChannelsResponse, error) {
			return nil, errors.New("database unreachable")
		},
	})

	_, err := port.GetChannels(t.Context(), &users.GetChannelsRequest{})

	require.Error(t, err)
	assert.Equal(t, codes.Unknown, status.Code(err))
	assert.Equal(t, status.Code(errors.New("database unreachable")), status.Code(err))
}

// The caller's deadline is the provider's: a provider must stop work the
// caller has given up on, as it would in process.
func TestServerSeesTheCallersDeadline(t *testing.T) {
	seen := make(chan time.Time, 1)
	port := usersOver(t, fakeUsers{
		channels: func(ctx context.Context, _ *users.GetChannelsRequest) (*users.GetChannelsResponse, error) {
			deadline, _ := ctx.Deadline()
			seen <- deadline
			return &users.GetChannelsResponse{}, nil
		},
	})

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	want, _ := ctx.Deadline()

	_, err := port.GetChannels(ctx, &users.GetChannelsRequest{})

	require.NoError(t, err)
	got := <-seen
	assert.WithinDuration(t, want, got, 100*time.Millisecond)
}

// A caller that gives up gets DeadlineExceeded, which the resilience policy
// treats as transient, as it treats an in-process timeout.
func TestClientGivesUpAtItsDeadline(t *testing.T) {
	port := usersOver(t, fakeUsers{
		channels: func(ctx context.Context, _ *users.GetChannelsRequest) (*users.GetChannelsResponse, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		},
	})

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	_, err := port.GetChannels(ctx, &users.GetChannelsRequest{})

	assert.Equal(t, codes.DeadlineExceeded, status.Code(err))
}
