package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/image"
	"github.com/moby/moby/api/types/mount"
)

func TestReplaceWithVerifiedDataVolume(t *testing.T) {
	for _, tc := range []struct {
		name string
		fail string
		want string
	}{
		{name: "Compose service reaches healthy"},
		{name: "Docker rejects creation", fail: "create", want: "create:"},
		{name: "wrong volume mounted", fail: "verify mounts", want: "did not match expected image and existing mounts"},
		{name: "old container cannot be stopped", fail: "stop", want: "stop old container"},
		{name: "old container cannot be removed", fail: "remove", want: "remove old container"},
		{name: "name taken after old container removal", fail: "rename", want: "rename staged container"},
		{name: "replacement start fails", fail: "start", want: "start replacement"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := runningService("web", map[string]string{"com.docker.compose.image": "sha256:running"})
			old.Mounts = []container.MountPoint{
				{Type: mount.TypeVolume, Name: "web-data", Destination: "/data", Driver: "local", RW: true},
				{Type: mount.TypeBind, Source: "/srv/web/config", Destination: "/config"},
			}
			old.HostConfig.Binds = []string{"/srv/web/config:/config:ro"}
			replacement := runningService("replacement", nil)
			replacement.Image = "sha256:updated"
			replacement.Config.Healthcheck = &container.HealthConfig{Test: []string{"CMD", "/health"}}
			replacement.Mounts = slices.Clone(old.Mounts)
			if tc.fail == "verify mounts" {
				replacement.Mounts[0].Name = "fresh-data"
			}
			replacement.State = &container.State{Status: "created"}
			target := targetImage{remoteImage: remoteImage{pinned: "sha256:updated", config: replacement.Image}}
			var actions []string

			app, _ := apiTestUpdater(t, func(w http.ResponseWriter, req *http.Request) {
				route := req.Method + " " + strings.TrimPrefix(req.URL.Path, "/v1.56")
				action := func(stage string, status int) bool {
					actions = append(actions, stage)
					if tc.fail == stage {
						http.Error(w, `{"message":"Docker could not complete operation"}`, http.StatusConflict)
						return false
					}
					w.WriteHeader(status)
					return true
				}
				switch route {
				case "GET /images/sha256:updated/json":
					fmt.Fprint(w, `{"Id":"sha256:updated"}`)
				case "POST /containers/create":
					var request struct {
						container.Config
						HostConfig container.HostConfig
					}
					if err := json.NewDecoder(req.Body).Decode(&request); err != nil {
						t.Fatal(err)
					}
					if request.Labels["com.docker.compose.image"] != replacement.Image || request.Image != old.Config.Image {
						t.Error("replacement lost its tracked tag or Compose image metadata")
					}
					mounts := request.HostConfig.Mounts
					if len(mounts) != 1 || mounts[0].Source != "web-data" || mounts[0].Target != "/data" ||
						mounts[0].VolumeOptions == nil || !mounts[0].VolumeOptions.NoCopy {
						t.Error("replacement was not configured to reuse the data volume")
					}
					if action("create", http.StatusCreated) {
						fmt.Fprint(w, `{"Id":"replacement"}`)
					}
				case "GET /containers/replacement/json":
					writeEngineJSON(t, w, replacement)
				case "GET /containers/web/json":
					writeEngineJSON(t, w, old)
				case "POST /containers/web/stop":
					action("stop", http.StatusNoContent)
				case "DELETE /containers/web":
					if req.URL.Query().Get("v") == "1" || req.URL.Query().Get("v") == "true" {
						t.Error("removal requested deleting the old data volume")
					}
					action("remove", http.StatusNoContent)
				case "POST /containers/replacement/rename":
					action("rename", http.StatusNoContent)
				case "POST /containers/replacement/start":
					if action("start", http.StatusNoContent) {
						replacement.State = &container.State{Running: true, Health: &container.Health{Status: container.Healthy}}
					}
				case "DELETE /containers/replacement":
					action("discard staging container", http.StatusNoContent)
				default:
					t.Errorf("unexpected Docker request: %s", route)
					w.WriteHeader(http.StatusInternalServerError)
				}
			})
			app.cfg.healthTimeout = time.Second
			opts, err := prepare(old, image.InspectResponse{}, nil, target)
			if err != nil {
				t.Fatal(err)
			}
			err = app.replace(t.Context(), old, opts, target)
			wantActions := []string{"create", "stop", "remove", "rename", "start"}
			if tc.fail == "verify mounts" {
				wantActions = []string{"create", "discard staging container"}
			} else if index := slices.Index(wantActions, tc.fail); index >= 0 {
				wantActions = wantActions[:index+1]
			}
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("replacement result = %v, want error containing %q", err, tc.want)
			}
			if !slices.Equal(actions, wantActions) {
				t.Fatalf("Docker actions = %q, want %q", actions, wantActions)
			}
		})
	}
}
