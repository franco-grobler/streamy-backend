package contracts_test

import (
	"reflect"
	"strings"
	"testing"

	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	"github.com/franco-grobler/streamy-backend/pkg/contracts/analytics"
	"github.com/franco-grobler/streamy-backend/pkg/contracts/auth"
	"github.com/franco-grobler/streamy-backend/pkg/contracts/comments"
	"github.com/franco-grobler/streamy-backend/pkg/contracts/engagement"
	"github.com/franco-grobler/streamy-backend/pkg/contracts/notifications"
	"github.com/franco-grobler/streamy-backend/pkg/contracts/playback"
	"github.com/franco-grobler/streamy-backend/pkg/contracts/playlists"
	"github.com/franco-grobler/streamy-backend/pkg/contracts/recommendations"
	"github.com/franco-grobler/streamy-backend/pkg/contracts/search"
	"github.com/franco-grobler/streamy-backend/pkg/contracts/transcode"
	"github.com/franco-grobler/streamy-backend/pkg/contracts/users"
	"github.com/franco-grobler/streamy-backend/pkg/contracts/video"
)

// The hand-written Port must match the generated server interface method for
// method, so that serving a Port over gRPC stays a mechanical wrapper. A Port
// that drifted would compile on its own and only fail when the adapter is
// written, which is when the micro-services build is least able to afford it.
func TestPortMatchesGeneratedServer(t *testing.T) {
	cases := map[string]struct{ port, server reflect.Type }{
		"auth": {
			reflect.TypeFor[auth.Port](),
			reflect.TypeFor[auth.AuthServiceServer](),
		},
		"users": {
			reflect.TypeFor[users.Port](),
			reflect.TypeFor[users.UsersServiceServer](),
		},
		"video": {
			reflect.TypeFor[video.Port](),
			reflect.TypeFor[video.VideoServiceServer](),
		},
		"transcode": {
			reflect.TypeFor[transcode.Port](),
			reflect.TypeFor[transcode.TranscodeServiceServer](),
		},
		"engagement": {
			reflect.TypeFor[engagement.Port](),
			reflect.TypeFor[engagement.EngagementServiceServer](),
		},
		"comments": {
			reflect.TypeFor[comments.Port](),
			reflect.TypeFor[comments.CommentsServiceServer](),
		},
		"playlists": {
			reflect.TypeFor[playlists.Port](),
			reflect.TypeFor[playlists.PlaylistsServiceServer](),
		},
		"search": {
			reflect.TypeFor[search.Port](),
			reflect.TypeFor[search.SearchServiceServer](),
		},
		"notifications": {
			reflect.TypeFor[notifications.Port](),
			reflect.TypeFor[notifications.NotificationsServiceServer](),
		},
		"analytics": {
			reflect.TypeFor[analytics.Port](),
			reflect.TypeFor[analytics.AnalyticsServiceServer](),
		},
		"recommendations": {
			reflect.TypeFor[recommendations.Port](),
			reflect.TypeFor[recommendations.RecommendationsServiceServer](),
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			want := exportedMethods(tc.server)
			got := exportedMethods(tc.port)
			if !reflect.DeepEqual(got, want) {
				t.Errorf("Port methods\n  %v\nwant the generated server's\n  %v", got, want)
			}
		})
	}
}

func exportedMethods(iface reflect.Type) map[string]reflect.Type {
	methods := map[string]reflect.Type{}
	for m := range iface.Methods() {
		if m.IsExported() {
			methods[m.Name] = m.Type
		}
	}

	return methods
}

// Every subject must belong to its publisher and name its payload: the
// message for streamy.<module>.<rest> is the PascalCase of <module>.<rest>, in
// the proto package streamy.<module>. Keeping that mechanical means a consumer
// never has to look up which type a subject carries.
func TestSubjectsNameTheirPayloads(t *testing.T) {
	subjects := map[string][]string{
		"auth": {
			auth.SubjectAccountDeleted,
		},
		"users": {
			users.SubjectProfileCreated,
			users.SubjectProfileDeleted,
			users.SubjectChannelCreated,
			users.SubjectChannelUpdated,
		},
		"video": {
			video.SubjectUploadCompleted,
			video.SubjectPublished,
			video.SubjectUpdated,
			video.SubjectVisibilityChanged,
			video.SubjectDeleted,
		},
		"transcode": {
			transcode.SubjectJobStarted,
			transcode.SubjectJobProgressed,
			transcode.SubjectJobCompleted,
			transcode.SubjectJobFailed,
		},
		"playback": {
			playback.SubjectSessionStarted,
			playback.SubjectHeartbeatRecorded,
			playback.SubjectViewRecorded,
		},
		"engagement": {
			engagement.SubjectRatingChanged,
			engagement.SubjectSubscriptionCreated,
			engagement.SubjectSubscriptionDeleted,
		},
		"comments": {
			comments.SubjectCommentCreated,
			comments.SubjectCommentDeleted,
			comments.SubjectCommentFlagged,
		},
		"playlists": {
			playlists.SubjectPlaylistChanged,
		},
		"notifications": {
			notifications.SubjectNotificationSent,
		},
	}

	for module, list := range subjects {
		for _, subject := range list {
			t.Run(subject, func(t *testing.T) {
				rest, ok := strings.CutPrefix(subject, "streamy."+module+".")
				if !ok {
					t.Fatalf("subject %q is not under streamy.%s", subject, module)
				}

				name := protoreflect.FullName("streamy." + module + "." + pascal(module+"."+rest))
				desc, err := protoregistry.GlobalFiles.FindDescriptorByName(name)
				if err != nil {
					t.Fatalf("subject %q has no payload %s: %v", subject, name, err)
				}
				if _, ok := desc.(protoreflect.MessageDescriptor); !ok {
					t.Fatalf("%s is not a message", name)
				}
			})
		}
	}
}

func pascal(dotted string) string {
	var b strings.Builder
	for part := range strings.SplitSeq(dotted, ".") {
		b.WriteString(strings.ToUpper(part[:1]) + part[1:])
	}

	return b.String()
}
