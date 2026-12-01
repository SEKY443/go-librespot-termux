package daemon

import (
	"cmp"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	connectpb "github.com/devgianlu/go-librespot/proto/spotify/connectstate"
	"github.com/devgianlu/go-librespot/spclient"
)

// The daemon can also act as a controller of the account's other Spotify
// Connect devices. It keeps the latest Cluster the connect-state service sent
// (as the reply to a state push, or in a ClusterUpdate), lists it, and asks the
// service to forward transfers and commands to another device.

// ErrRemote reports that the connect-state service refused a request aimed at
// another device.
var ErrRemote = errors.New("connect-state request refused")

// connectControlTimeout bounds a request made to the connect-state service for
// another device.
const connectControlTimeout = 15 * time.Second

// remoteMetaRetry is how long a track that was looked up for the cluster and is
// still unknown waits before it is asked for again.
const remoteMetaRetry = 30 * time.Second

// maxRemoteVolume is the top of the volume scale of the Connect protocol.
const maxRemoteVolume = 65535

// setCluster records a cluster from the service. Runs on the Run goroutine.
func (p *AppPlayer) setCluster(c *connectpb.Cluster) {
	if c == nil {
		return
	}
	p.cluster = c
	p.clusterAt = time.Now()
}

// connectDevices describes the latest cluster. It returns nil when none was
// received yet. Runs on the Run goroutine.
func (p *AppPlayer) connectDevices(now time.Time) *ApiConnectDevices {
	c := p.cluster
	if c == nil {
		return nil
	}

	resp := &ApiConnectDevices{ActiveDeviceId: c.GetActiveDeviceId(), Devices: []ApiConnectDevice{}}
	for id, d := range c.GetDevice() {
		if d == nil {
			continue
		}
		resp.Devices = append(resp.Devices, ApiConnectDevice{
			Id:          id,
			Name:        d.GetName(),
			Type:        strings.ToLower(d.GetDeviceType().String()),
			Volume:      int32(d.GetVolume()),
			IsSelf:      id == p.app.deviceId,
			IsActive:    id == c.GetActiveDeviceId(),
			IsOffline:   d.GetIsOffline(),
			CanTransfer: len(d.GetDisallowTransferReasons()) == 0,
		})
	}

	// A stable order keeps the list from jumping around between polls.
	sort.Slice(resp.Devices, func(i, j int) bool { return resp.Devices[i].Id < resp.Devices[j].Id })

	if ps := c.GetPlayerState(); ps != nil && ps.GetTrack().GetUri() != "" {
		meta := ps.GetTrack().GetMetadata()
		position := ps.GetPositionAsOfTimestamp()
		if ps.GetIsPlaying() && !ps.GetIsPaused() && ps.GetTimestamp() > 0 {
			speed := ps.GetPlaybackSpeed()
			if speed == 0 {
				speed = 1
			}
			if elapsed := now.UnixMilli() - ps.GetTimestamp(); elapsed > 0 {
				position += int64(float64(elapsed) * speed)
			}
		}
		if d := ps.GetDuration(); d > 0 && position > d {
			position = d
		}

		resp.ApiConnectNowPlaying = &ApiConnectNowPlaying{
			AlbumCoverUrl: p.clusterCoverUrl(meta),
			ContextUri:    ps.GetContextUri(),
			TrackUri:      ps.GetTrack().GetUri(),
			TrackName:     meta["title"],
			ArtistName:    meta["artist_name"],
			AlbumName:     meta["album_title"],
			Paused:        ps.GetIsPaused(),
			Playing:       ps.GetIsPlaying() && !ps.GetIsPaused(),
			Position:      position,
			Duration:      ps.GetDuration(),
		}
		p.completeNowPlaying(resp.ApiConnectNowPlaying, now)
	}

	return resp
}

// completeNowPlaying fills what the active device left out of np from the
// track's own metadata, looking that up when it is not cached yet: a device may
// name little more than the uri of what it plays.
func (p *AppPlayer) completeNowPlaying(np *ApiConnectNowPlaying, now time.Time) {
	if p.meta == nil || p.prodInfo == nil || (np.TrackName != "" && np.AlbumCoverUrl != nil) {
		return
	}
	if _, ok := metaExtensionKind(np.TrackUri); !ok {
		return
	}

	media := p.meta.cache.get(np.TrackUri)
	if media == nil {
		p.lookUpRemoteTrack(np.TrackUri, now)
		return
	}

	track := p.newApiResponseStatusMedia(media, 0)
	np.TrackName = cmp.Or(np.TrackName, track.Name)
	np.ArtistName = cmp.Or(np.ArtistName, strings.Join(track.ArtistNames, ", "))
	np.AlbumName = cmp.Or(np.AlbumName, track.AlbumName)
	np.AlbumCoverUrl = cmp.Or(np.AlbumCoverUrl, track.AlbumCoverUrl)
	np.Duration = cmp.Or(np.Duration, int64(track.Duration))
}

// lookUpRemoteTrack fetches a cluster track's metadata off the player loop.
// Runs on the Run goroutine.
func (p *AppPlayer) lookUpRemoteTrack(uri string, now time.Time) {
	if uri == p.remoteMetaUri && now.Sub(p.remoteMetaAt) < remoteMetaRetry {
		return
	}
	p.remoteMetaUri, p.remoteMetaAt = uri, now

	meta, log := p.meta, p.app.log
	p.goDetached(metaFetchTimeout, func(ctx context.Context) {
		if _, err := meta.fetchBatch(ctx, []string{uri}); err != nil {
			log.WithError(err).Warn("failed fetching metadata of another device's track")
		}
	})
}

// takeAwaitedMetadata reports, once, that a track looked up for the cluster has
// arrived, which makes the cluster worth announcing again.
func (p *AppPlayer) takeAwaitedMetadata() bool {
	if p.meta == nil || p.remoteMetaUri == "" || p.meta.cache.get(p.remoteMetaUri) == nil {
		return false
	}
	p.remoteMetaUri = ""
	return true
}

// emitCluster announces the latest cluster to API clients.
func (p *AppPlayer) emitCluster() {
	if resp := p.connectDevices(time.Now()); resp != nil {
		p.app.server.Emit(&ApiEvent{Type: ApiEventTypeCluster, Data: resp})
	}
}

// isSpotifyImageUrl reports whether value is an https address on one of
// Spotify's image hosts. The metadata comes from another device, so an address
// anywhere else is not handed on for API clients to load.
func isSpotifyImageUrl(value string) bool {
	u, err := url.Parse(value)
	if err != nil || u.Scheme != "https" || u.User != nil {
		return false
	}

	host := strings.ToLower(u.Hostname())
	return strings.HasSuffix(host, ".scdn.co") || strings.HasSuffix(host, ".spotifycdn.com")
}

// clusterCoverUrl returns the web address of the cover named by a cluster
// track's metadata, preferring the larger ones, or nil.
func (p *AppPlayer) clusterCoverUrl(meta map[string]string) *string {
	for _, key := range []string{"image_large_url", "image_xlarge_url", "image_url"} {
		value := meta[key]
		if isSpotifyImageUrl(value) {
			return &value
		}

		id, found := strings.CutPrefix(value, "spotify:image:")
		if !found || p.prodInfo == nil {
			continue
		}
		if fileId, err := hex.DecodeString(id); err == nil && len(fileId) > 0 {
			if cover := p.prodInfo.ImageUrl(fileId); cover != nil {
				return cover
			}
		}
	}

	return nil
}

// remoteDevice checks that id names a device of the latest cluster, other than
// this one unless allowSelf: a transfer may bring the playback here.
func (p *AppPlayer) remoteDevice(id string, allowSelf bool) error {
	if id == "" || (id == p.app.deviceId && !allowSelf) {
		return ErrBadRequest
	}
	if p.cluster == nil || p.cluster.GetDevice()[id] == nil {
		return ErrNotFound
	}
	return nil
}

// connectControlRequest decides what to send for an API request: the request
// kind, the HTTP method and the body.
func connectControlRequest(req ApiRequest) (method, kind string, body any, err error) {
	switch data := req.Data.(type) {
	case ApiConnectTransfer:
		options := map[string]any{"restore_paused": "restore"}
		if data.Paused {
			options["restore_paused"] = "pause"
		}
		return http.MethodPost, "connect/transfer", map[string]any{"transfer_options": options}, nil
	case ApiConnectCommand:
		switch data.Endpoint {
		case "pause", "resume", "skip_next", "skip_prev":
			return http.MethodPost, "player/command", map[string]any{"command": map[string]any{"endpoint": string(data.Endpoint)}}, nil
		case "seek_to":
			if data.Position < 0 {
				return "", "", nil, ErrBadRequest
			}
			return http.MethodPost, "player/command", map[string]any{"command": map[string]any{"endpoint": "seek_to", "value": data.Position}}, nil
		case "set_volume":
			if data.Volume < 0 || data.Volume > maxRemoteVolume {
				return "", "", nil, ErrBadRequest
			}
			return http.MethodPut, "connect/volume", map[string]any{"volume": data.Volume}, nil
		case "play":
			if !strings.HasPrefix(data.Uri, "spotify:") {
				return "", "", nil, ErrBadRequest
			}
			skipTo := map[string]any{}
			if data.SkipToUri != "" {
				if !strings.HasPrefix(data.SkipToUri, "spotify:") {
					return "", "", nil, ErrBadRequest
				}
				skipTo["track_uri"] = data.SkipToUri
			}
			options := map[string]any{"license": "tft", "skip_to": skipTo, "player_options_override": map[string]any{}}
			if data.Paused {
				options["initially_paused"] = true
			}
			return http.MethodPost, "player/command", map[string]any{"command": map[string]any{
				"endpoint":    "play",
				"context":     map[string]any{"uri": data.Uri, "url": "context://" + data.Uri, "metadata": map[string]any{}},
				"play_origin": map[string]any{"feature_identifier": "harmony", "feature_version": "go-librespot"},
				"options":     options,
			}}, nil
		}
	}
	return "", "", nil, ErrBadRequest
}

// handleConnectControl answers an API request to transfer to, or command,
// another device. The service call runs off the player loop.
func (p *AppPlayer) handleConnectControl(req ApiRequest) (any, error) {
	var deviceId string
	_, isTransfer := req.Data.(ApiConnectTransfer)
	switch data := req.Data.(type) {
	case ApiConnectTransfer:
		deviceId = data.DeviceId
	case ApiConnectCommand:
		deviceId = data.DeviceId
	}

	method, kind, body, err := connectControlRequest(req)
	if err != nil {
		return nil, err
	}
	if err := p.remoteDevice(deviceId, isTransfer); err != nil {
		return nil, err
	}

	spc := p.sess.Spclient()
	spotConnId := p.spotConnId
	reply := apiReply(req)
	p.goDetached(connectControlTimeout, func(ctx context.Context) {
		if _, err := spc.ConnectControl(ctx, method, kind, spotConnId, deviceId, body); err != nil {
			var remote *spclient.RemoteError
			if errors.As(err, &remote) {
				p.app.log.Warnf("connect-state %s refused with status %d", kind, remote.Status)
				err = fmt.Errorf("%w: status %d", ErrRemote, remote.Status)
			}
			reply.done(nil, err)
			return
		}
		reply.done(nil, nil)
	})

	return nil, errReplyDeferred
}
