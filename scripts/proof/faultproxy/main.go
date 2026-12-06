// Command faultproxy stands between the daemon and the Docker socket, for
// scripts/proof/reset-faults.sh. It refuses the removal of the container
// whose id is in /run/faulty/remove, and the kill of the container whose id
// is in /run/faulty/kill, as an engine that cannot do them. It passes every
// other request to /var/run/docker.sock, over a connection of its own.
//
// Start it, then give the daemon --docker-host unix:///run/faultydocker.sock.
package main

import (
	"bufio"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
)

const listen, upstream = "/run/faultydocker.sock", "/var/run/docker.sock"

// refused reports whether the file named holds an id that path is about.
func refused(file, path string) bool {
	b, _ := os.ReadFile("/run/faulty/" + file)
	id := strings.TrimSpace(string(b))
	return id != "" && strings.HasPrefix(path, "/containers/"+id)
}

func serve(c net.Conn) {
	defer c.Close()
	br := bufio.NewReader(c)
	req, err := http.ReadRequest(br)
	if err != nil {
		return
	}
	// The API version comes first in the path: /v1.41/containers/...
	p := req.URL.Path
	if i := strings.Index(p, "/containers/"); i >= 0 {
		p = p[i:]
	}
	if (req.Method == "DELETE" && refused("remove", p)) || (req.Method == "POST" && strings.HasSuffix(p, "/kill") && refused("kill", p)) {
		body := `{"message":"refused by faultproxy: device or resource busy"}`
		io.WriteString(c, "HTTP/1.1 500 Internal Server Error\r\nContent-Type: application/json\r\nConnection: close\r\nContent-Length: "+strconv.Itoa(len(body))+"\r\n\r\n"+body)
		log.Printf("refused %s %s", req.Method, req.URL.Path)
		return
	}
	up, err := net.Dial("unix", upstream)
	if err != nil {
		return
	}
	defer up.Close()
	// One request on each connection, so that each one is seen here. An
	// exec takes the connection over; it then carries the process's streams.
	upgrade := req.Header.Get("Upgrade") != ""
	req.Close = !upgrade
	if err := req.Write(up); err != nil {
		return
	}
	if upgrade {
		go func() {
			io.Copy(up, br)
			up.(*net.UnixConn).CloseWrite()
		}()
	}
	io.Copy(c, up)
}

func main() {
	os.Remove(listen)
	l, err := net.Listen("unix", listen)
	if err != nil {
		log.Fatal(err)
	}
	for {
		c, err := l.Accept()
		if err != nil {
			log.Fatal(err)
		}
		go serve(c)
	}
}
