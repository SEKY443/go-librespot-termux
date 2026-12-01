//go:build test_unit

package daemon

import (
	"context"
	"errors"
	"testing"
	"time"

	librespot "github.com/devgianlu/go-librespot"
	connectpb "github.com/devgianlu/go-librespot/proto/spotify/connectstate"
	extmetadatapb "github.com/devgianlu/go-librespot/proto/spotify/extendedmetadata"
	"github.com/stretchr/testify/require"
)

func TestConnectDevicesNoCluster(t *testing.T) {
	p := &AppPlayer{app: &App{deviceId: thisDevice}}
	require.Nil(t, p.connectDevices(time.Now()))
	require.ErrorIs(t, p.remoteDevice(otherDevice, false), ErrNotFound)
	p.setCluster(nil)
	require.Nil(t, p.cluster)
}

func TestConnectDevicesListsClusterAndExtrapolates(t *testing.T) {
	p := &AppPlayer{app: &App{deviceId: thisDevice}}
	now := time.UnixMilli(1_000_000)
	p.setCluster(&connectpb.Cluster{
		ActiveDeviceId: otherDevice,
		Device: map[string]*connectpb.DeviceInfo{
			thisDevice:  {Name: "me"},
			otherDevice: {Name: "phone", Volume: 100, DisallowTransferReasons: []string{"x"}},
		},
		PlayerState: &connectpb.PlayerState{
			Timestamp: 998_000, PositionAsOfTimestamp: 5_000, Duration: 60_000, IsPlaying: true,
			Track: &connectpb.ProvidedTrack{Uri: "spotify:track:a", Metadata: map[string]string{"title": "T"}},
		},
	})

	got := p.connectDevices(now)
	require.Len(t, got.Devices, 2)
	require.True(t, !got.Devices[0].IsSelf && got.Devices[0].IsActive && !got.Devices[0].CanTransfer)
	require.Equal(t, int64(7_000), got.ApiConnectNowPlaying.Position)
	require.Equal(t, "T", got.ApiConnectNowPlaying.TrackName)
	require.True(t, got.ApiConnectNowPlaying.Playing)

	require.NoError(t, p.remoteDevice(otherDevice, false))
	require.ErrorIs(t, p.remoteDevice(thisDevice, false), ErrBadRequest)
	require.NoError(t, p.remoteDevice(thisDevice, true))
}

func TestConnectControlRequest(t *testing.T) {
	m, k, _, err := connectControlRequest(ApiRequest{Data: ApiConnectCommand{Endpoint: "set_volume", Volume: 100}})
	require.NoError(t, err)
	require.Equal(t, "PUT", m)
	require.Equal(t, "connect/volume", k)

	_, _, _, err = connectControlRequest(ApiRequest{Data: ApiConnectCommand{Endpoint: "set_volume", Volume: 70000}})
	require.ErrorIs(t, err, ErrBadRequest)
	_, _, _, err = connectControlRequest(ApiRequest{Data: ApiConnectCommand{Endpoint: "play", Uri: "http://x"}})
	require.ErrorIs(t, err, ErrBadRequest)
	_, _, _, err = connectControlRequest(ApiRequest{Data: ApiConnectCommand{Endpoint: "nope"}})
	require.ErrorIs(t, err, ErrBadRequest)
}

func TestConnectControlRequestPlay(t *testing.T) {
	command := func(body any) map[string]any {
		return body.(map[string]any)["command"].(map[string]any)
	}

	_, _, body, err := connectControlRequest(ApiRequest{Data: ApiConnectCommand{Endpoint: "play", Uri: "spotify:album:a"}})
	require.NoError(t, err)
	options := command(body)["options"].(map[string]any)
	require.Empty(t, options["skip_to"])
	require.NotContains(t, options, "initially_paused")

	_, kind, body, err := connectControlRequest(ApiRequest{Data: ApiConnectCommand{
		Endpoint: "play", Uri: "spotify:album:a", SkipToUri: "spotify:track:b", Paused: true,
	}})
	require.NoError(t, err)
	require.Equal(t, "player/command", kind)
	options = command(body)["options"].(map[string]any)
	require.Equal(t, map[string]any{"track_uri": "spotify:track:b"}, options["skip_to"])
	require.Equal(t, true, options["initially_paused"])

	_, _, _, err = connectControlRequest(ApiRequest{Data: ApiConnectCommand{Endpoint: "play", Uri: "spotify:album:a", SkipToUri: "http://x"}})
	require.ErrorIs(t, err, ErrBadRequest)
}

// Spotify's own clients may name only the uri of what they play, leaving the
// metadata a controller draws from empty.
func TestConnectDevicesLooksUpWhatTheDeviceDoesNotName(t *testing.T) {
	uri := trackUri(0x01)
	fetch, requests := recordingFetch(echoMetadata)
	cache := newTrackMetaCache(10)
	p := &AppPlayer{
		ctx:      context.Background(),
		app:      &App{deviceId: thisDevice, cfg: &Config{}},
		prodInfo: &ProductInfo{},
		meta:     &metaFetcher{log: &librespot.NullLogger{}, cache: cache, fetch: fetch, cached: make(chan struct{}, 1)},
	}
	p.setCluster(&connectpb.Cluster{
		ActiveDeviceId: otherDevice,
		PlayerState:    &connectpb.PlayerState{IsPlaying: true, Track: &connectpb.ProvidedTrack{Uri: uri}},
	})

	first := p.connectDevices(time.Now()).ApiConnectNowPlaying
	require.Empty(t, first.TrackName)
	select {
	case <-p.meta.cached:
	case <-time.After(5 * time.Second):
		t.Fatal("the track was never looked up")
	}

	got := p.connectDevices(time.Now()).ApiConnectNowPlaying
	// echoMetadata names each track after its uri.
	require.Equal(t, uri, got.TrackName)
	require.Equal(t, "Artist", got.ArtistName)
	require.Equal(t, "Album", got.AlbumName)
	require.Equal(t, int64(1000), got.Duration)
	require.Equal(t, [][]string{{uri}}, requests())
	require.True(t, p.takeAwaitedMetadata(), "the app must be told that the track is now known")
	require.False(t, p.takeAwaitedMetadata(), "only once")
}

func TestConnectDevicesKeepsWhatTheDeviceNamesAndDoesNotAskAgainAtOnce(t *testing.T) {
	asked := make(chan struct{}, 10)
	p := &AppPlayer{
		ctx:      context.Background(),
		app:      &App{deviceId: thisDevice, log: &librespot.NullLogger{}, cfg: &Config{}},
		prodInfo: &ProductInfo{},
		meta: &metaFetcher{
			log: &librespot.NullLogger{}, cache: newTrackMetaCache(10), cached: make(chan struct{}, 1),
			fetch: func(context.Context, *extmetadatapb.BatchedEntityRequest) (*extmetadatapb.BatchedExtensionResponse, error) {
				asked <- struct{}{}
				return nil, errors.New("refused")
			},
		},
	}
	state := func(b byte, meta map[string]string) *connectpb.Cluster {
		return &connectpb.Cluster{PlayerState: &connectpb.PlayerState{Track: &connectpb.ProvidedTrack{Uri: trackUri(b), Metadata: meta}}}
	}

	// A device that names the title and cover costs no request.
	p.setCluster(state(0x01, map[string]string{"title": "T", "image_url": "https://i.scdn.co/image/x"}))
	require.Equal(t, "T", p.connectDevices(time.Now()).ApiConnectNowPlaying.TrackName)

	// A refused lookup is not repeated by the next poll.
	p.setCluster(state(0x02, nil))
	p.connectDevices(time.Now())
	select {
	case <-asked:
	case <-time.After(5 * time.Second):
		t.Fatal("the track was never looked up")
	}
	p.connectDevices(time.Now())
	select {
	case <-asked:
		t.Fatal("asked again at once")
	case <-time.After(200 * time.Millisecond):
	}
	require.False(t, p.takeAwaitedMetadata())

	// Without the metadata cache the answer stays as the device gave it.
	p.meta = nil
	require.Empty(t, p.connectDevices(time.Now()).ApiConnectNowPlaying.TrackName)
}
