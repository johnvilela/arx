package docker

import (
	"io"
	"net"
	"net/http"
	"testing"
)

func TestVolumePath(t *testing.T) {
	const dir = "/var/lib/docker/volumes/arx-s42_data/_data"
	const local = `{"Name":"arx-s42_data","Driver":"local","Mountpoint":"` + dir + `","Labels":{"com.docker.compose.project":"arx-s42","com.docker.compose.volume":"data"}}`
	for _, tc := range []struct {
		containers, volume string
		restore, valid     bool
	}{
		{"[]", local, false, true},
		{`[{"State":"exited"}]`, local, true, true},
		{`[{"State":"running","Mounts":[{"Name":"arx-s42_data"}]}]`, local, false, false},
		{`[{"State":"paused","Labels":{"com.docker.compose.project":"arx-s42"}}]`, local, true, false},
		{"[]", `{}`, false, false},
		{"[]", "", false, false},
		{"invalid", local, false, false},
	} {
		socket := t.TempDir() + "/docker.sock"
		ln, err := net.Listen("unix", socket)
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		go http.Serve(ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.Method + " " + r.URL.Path {
			case "GET /containers/json":
				io.WriteString(w, tc.containers)
				return
			case "POST /volumes/create":
				w.WriteHeader(http.StatusCreated)
			case "GET /volumes/arx-s42_data":
			default:
				t.Error(r.URL)
			}
			io.WriteString(w, tc.volume)
		}))
		got, err := VolumePath(t.Context(), socket, "arx-s42", "data", tc.restore)
		if (err == nil) != tc.valid || tc.valid && got != dir {
			t.Fatalf("VolumePath = %q, %v for %+v", got, err, tc)
		}
	}
}
