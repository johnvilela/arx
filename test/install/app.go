//go:build ignore

// The app of the installer tests. In a container, it answers every request
// with one line. With an address, it is the registry that gives its own image
// to Docker: Compose always pulls, and the tests never pull an external app.
// With URLs, it asks each one and prints the answer. With dns, it is the name
// server of a cloud: each name has the address 203.0.113.80.
package main

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path"
	"runtime"
	"strings"
	"syscall"
	"time"
)

func main() {
	if len(os.Args) == 1 {
		log.Fatal(http.ListenAndServe(":80", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.WriteString(w, "hello from the app\n")
		})))
	}
	if os.Args[1] == "dns" {
		log.Fatal(serveDNS())
	}
	if strings.HasPrefix(os.Args[1], "http") {
		client := http.Client{Timeout: 5 * time.Second}
		for _, url := range os.Args[1:] {
			if res, err := client.Get(url); errors.Is(err, syscall.ECONNREFUSED) {
				fmt.Println("answer refused")
			} else if err != nil {
				fmt.Println("answer", err)
			} else {
				fmt.Println("answer", res.StatusCode)
			}
		}
		return
	}
	// The image has one layer with one file: this program.
	program, err := os.ReadFile("/proc/self/exe")
	if err != nil {
		log.Fatal(err)
	}
	var layer bytes.Buffer
	files := tar.NewWriter(&layer)
	files.WriteHeader(&tar.Header{Name: "app", Mode: 0o755, Size: int64(len(program))})
	files.Write(program)
	files.Close()
	// add keeps a part of the image under its digest, and returns how the
	// other parts name it.
	parts, types := map[string][]byte{}, map[string]string{}
	add := func(kind string, content []byte) map[string]any {
		digest := fmt.Sprintf("sha256:%x", sha256.Sum256(content))
		parts[digest], types[digest] = content, "application/vnd.oci.image."+kind
		return map[string]any{"mediaType": types[digest], "digest": digest, "size": len(content)}
	}
	// The layer has no compression: its digest is also its diff ID.
	root := add("layer.v1.tar", layer.Bytes())
	config, _ := json.Marshal(map[string]any{
		"architecture": runtime.GOARCH, "os": "linux",
		"config": map[string]any{"Entrypoint": []string{"/app"}},
		"rootfs": map[string]any{"type": "layers", "diff_ids": []any{root["digest"]}},
	})
	manifest, _ := json.Marshal(map[string]any{
		"schemaVersion": 2, "mediaType": "application/vnd.oci.image.manifest.v1+json",
		"config": add("config.v1+json", config), "layers": []any{root},
	})
	latest := add("manifest.v1+json", manifest)["digest"].(string)
	log.Fatal(http.ListenAndServe(os.Args[1], http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Docker asks for a part by its digest, and for the manifest by a tag.
		digest := path.Base(r.URL.Path)
		if parts[digest] == nil {
			digest = latest
		}
		w.Header().Set("Content-Type", types[digest])
		w.Header().Set("Docker-Content-Digest", digest)
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(parts[digest]))
	})))
}

func serveDNS() error {
	conn, err := net.ListenPacket("udp", "169.254.169.254:53")
	if err != nil {
		return err
	}
	for query := make([]byte, 512); ; {
		n, from, err := conn.ReadFrom(query)
		if err != nil {
			return err
		}
		// After the header of 12 bytes: the name, a zero, the type and the class.
		end := 12 + bytes.IndexByte(query[12:n], 0) + 5
		answer := append([]byte{query[0], query[1], 0x81, 0x80, 0, 1, 0, 0, 0, 0, 0, 0}, query[12:end]...)
		if query[end-3] == 1 { // type A: IPv4
			answer[7] = 1
			answer = append(answer, 0xc0, 12, 0, 1, 0, 1, 0, 0, 0, 0, 0, 4, 203, 0, 113, 80)
		}
		conn.WriteTo(answer, from)
	}
}
