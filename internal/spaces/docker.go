package spaces

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
)

// Docker is the slice of the Docker Engine API the runner needs, spoken over its unix socket.
type Docker struct {
	client *http.Client
}

// NewDocker talks to the Engine API on socket, a unix socket path or a unix:// URL.
func NewDocker(socket string) *Docker {
	socket = strings.TrimPrefix(socket, "unix://")
	return &Docker{client: &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socket)
		},
	}}}
}

type dockerError struct {
	Status  int
	Message string
}

func (e *dockerError) Error() string { return fmt.Sprintf("docker: %d %s", e.Status, e.Message) }

func isNotFound(err error) bool {
	var de *dockerError
	return errors.As(err, &de) && de.Status == http.StatusNotFound
}

func (d *Docker) do(ctx context.Context, method, path string, query url.Values, contentType string, body io.Reader) (*http.Response, error) {
	u := "http://docker" + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	res, err := d.client.Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode >= 400 {
		defer res.Body.Close()
		var msg struct{ Message string }
		data, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
		if json.Unmarshal(data, &msg) != nil || msg.Message == "" {
			msg.Message = strings.TrimSpace(string(data))
		}
		return nil, &dockerError{Status: res.StatusCode, Message: msg.Message}
	}
	return res, nil
}

func (d *Docker) json(ctx context.Context, method, path string, query url.Values, in, out any) error {
	var body io.Reader
	contentType := ""
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body, contentType = bytes.NewReader(data), "application/json"
	}
	res, err := d.do(ctx, method, path, query, contentType, body)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if out == nil {
		_, _ = io.Copy(io.Discard, res.Body)
		return nil
	}
	return json.NewDecoder(res.Body).Decode(out)
}

// Build builds the tar context into tag, streaming the build output to log.
func (d *Docker) Build(ctx context.Context, buildContext io.Reader, tag, dockerfile, network string, buildArgs map[string]string, log io.Writer) error {
	q := url.Values{"t": {tag}, "rm": {"1"}, "forcerm": {"1"}}
	if network != "" {
		q.Set("networkmode", network)
	}
	if dockerfile != "" {
		q.Set("dockerfile", dockerfile)
	}
	if len(buildArgs) > 0 {
		args, _ := json.Marshal(buildArgs)
		q.Set("buildargs", string(args))
	}
	res, err := d.do(ctx, http.MethodPost, "/build", q, "application/x-tar", buildContext)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	dec := json.NewDecoder(bufio.NewReader(res.Body))
	for {
		var msg struct {
			Stream string `json:"stream"`
			Status string `json:"status"`
			Error  string `json:"error"`
		}
		if err := dec.Decode(&msg); err == io.EOF {
			return nil
		} else if err != nil {
			return fmt.Errorf("read build output: %w", err)
		}
		if msg.Error != "" {
			fmt.Fprintln(log, msg.Error)
			return errors.New(strings.TrimSpace(msg.Error))
		}
		if msg.Stream != "" {
			io.WriteString(log, msg.Stream)
		} else if msg.Status != "" {
			fmt.Fprintln(log, msg.Status)
		}
	}
}

type imageConfig struct {
	Entrypoint []string
	Cmd        []string
	User       string
	WorkingDir string
	Env        []string
}

// ImageConfig returns the run configuration baked into an image.
func (d *Docker) ImageConfig(ctx context.Context, image string) (imageConfig, error) {
	var out struct{ Config imageConfig }
	err := d.json(ctx, http.MethodGet, "/images/"+url.PathEscape(image)+"/json", nil, nil, &out)
	return out.Config, err
}

type containerSpec struct {
	Name       string
	Image      string
	Env        []string
	Entrypoint []string
	Cmd        []string
	User       string
	Labels     map[string]string
	Network    string
	// Mounts needs FUSE inside the container.
	Fuse bool
	// GPUs requests NVIDIA GPUs: "all" or comma-separated device IDs; empty for none.
	GPUs string
	// AMDGPUs passes AMD GPUs for ROCm: "all" or comma-separated /dev/dri render nodes; empty for none.
	AMDGPUs string
}

// Create creates a container and returns its ID.
func (d *Docker) Create(ctx context.Context, s containerSpec) (string, error) {
	// Init reaps orphans such as an exited hf-mount; without it a zombie can keep the container from being removed.
	host := map[string]any{"NetworkMode": s.Network, "Init": true}
	var devices []map[string]string
	var securityOpt []string
	device := func(path string) {
		devices = append(devices, map[string]string{"PathOnHost": path, "PathInContainer": path, "CgroupPermissions": "rwm"})
	}
	if s.Fuse {
		host["CapAdd"] = []string{"SYS_ADMIN"}
		device("/dev/fuse")
		securityOpt = append(securityOpt, "apparmor=unconfined")
	}
	if s.AMDGPUs != "" {
		// ROCm's container recipe: the kernel driver, the render nodes, the video group, no seccomp filter.
		device("/dev/kfd")
		if s.AMDGPUs == "all" {
			device("/dev/dri")
		} else {
			for _, node := range strings.Split(s.AMDGPUs, ",") {
				device("/dev/dri/" + strings.TrimPrefix(strings.TrimSpace(node), "/dev/dri/"))
			}
		}
		host["GroupAdd"] = []string{"video"}
		securityOpt = append(securityOpt, "seccomp=unconfined")
	}
	if devices != nil {
		host["Devices"] = devices
	}
	if securityOpt != nil {
		host["SecurityOpt"] = securityOpt
	}
	if s.GPUs != "" {
		req := map[string]any{"Driver": "nvidia", "Capabilities": [][]string{{"gpu"}}}
		if s.GPUs == "all" {
			req["Count"] = -1
		} else {
			req["DeviceIDs"] = strings.Split(s.GPUs, ",")
		}
		host["DeviceRequests"] = []map[string]any{req}
	}
	body := map[string]any{
		"Image":      s.Image,
		"Env":        s.Env,
		"Labels":     s.Labels,
		"HostConfig": host,
	}
	if s.Entrypoint != nil {
		body["Entrypoint"] = s.Entrypoint
	}
	if s.Cmd != nil {
		body["Cmd"] = s.Cmd
	}
	if s.User != "" {
		body["User"] = s.User
	}
	var out struct{ ID string }
	err := d.json(ctx, http.MethodPost, "/containers/create", url.Values{"name": {s.Name}}, body, &out)
	return out.ID, err
}

// CopyTo extracts a tar archive into dir of a container.
func (d *Docker) CopyTo(ctx context.Context, id, dir string, archive io.Reader) error {
	res, err := d.do(ctx, http.MethodPut, "/containers/"+id+"/archive", url.Values{"path": {dir}}, "application/x-tar", archive)
	if err != nil {
		return err
	}
	res.Body.Close()
	return nil
}

func (d *Docker) Start(ctx context.Context, id string) error {
	return d.json(ctx, http.MethodPost, "/containers/"+id+"/start", nil, nil, nil)
}

// Remove force-removes a container; a missing one is not an error.
func (d *Docker) Remove(ctx context.Context, id string) error {
	err := d.json(ctx, http.MethodDelete, "/containers/"+url.PathEscape(id), url.Values{"force": {"1"}}, nil, nil)
	if isNotFound(err) {
		return nil
	}
	return err
}

type containerState struct {
	Running   bool
	ExitCode  int
	Error     string
	OOMKilled bool
}

type containerInfo struct {
	ID     string
	State  containerState
	Config struct{ Labels map[string]string }
	IP     string
}

// Inspect reports a container's state and its address on network.
func (d *Docker) Inspect(ctx context.Context, id, network string) (containerInfo, error) {
	var out struct {
		ID              string
		State           containerState
		Config          struct{ Labels map[string]string }
		NetworkSettings struct {
			Networks map[string]struct{ IPAddress string }
		}
	}
	if err := d.json(ctx, http.MethodGet, "/containers/"+url.PathEscape(id)+"/json", nil, nil, &out); err != nil {
		return containerInfo{}, err
	}
	info := containerInfo{ID: out.ID, State: out.State, Config: out.Config}
	if n, ok := out.NetworkSettings.Networks[network]; ok {
		info.IP = n.IPAddress
	}
	for _, n := range out.NetworkSettings.Networks {
		if info.IP == "" {
			info.IP = n.IPAddress
		}
	}
	return info, nil
}

// List returns the IDs of all containers, running or not, carrying label.
func (d *Docker) List(ctx context.Context, label string) ([]string, error) {
	filters, _ := json.Marshal(map[string][]string{"label": {label}})
	var out []struct{ ID string }
	if err := d.json(ctx, http.MethodGet, "/containers/json", url.Values{"all": {"1"}, "filters": {string(filters)}}, nil, &out); err != nil {
		return nil, err
	}
	ids := make([]string, len(out))
	for i, c := range out {
		ids[i] = c.ID
	}
	return ids, nil
}

// Logs returns up to tail lines of a container's combined output.
func (d *Docker) Logs(ctx context.Context, id string, tail int) (string, error) {
	res, err := d.do(ctx, http.MethodGet, "/containers/"+url.PathEscape(id)+"/logs", url.Values{"stdout": {"1"}, "stderr": {"1"}, "tail": {fmt.Sprint(tail)}}, "", nil)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	var b strings.Builder
	// Without a TTY the stream is multiplexed: an 8-byte header (stream, 0, 0, 0, size) per frame.
	r := bufio.NewReader(res.Body)
	header := make([]byte, 8)
	for {
		if _, err := io.ReadFull(r, header); err != nil {
			break
		}
		size := int64(header[4])<<24 | int64(header[5])<<16 | int64(header[6])<<8 | int64(header[7])
		if _, err := io.CopyN(&b, r, size); err != nil {
			break
		}
	}
	return b.String(), nil
}
