package spaces

import (
	"archive/tar"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	labelSpace = "huggingfox.space"
	labelPort  = "huggingfox.space.port"
	labelSHA   = "huggingfox.space.sha"
)

// dockerRunner runs each Space as a container on a shared network, built from a generated or its own Dockerfile.
type dockerRunner struct {
	cfg    Config
	docker *Docker
	host   func(sub string) string
}

func (r *dockerRunner) mounts() bool { return r.cfg.HFMount != "" && r.cfg.Entrypoint != "" }

func (r *dockerRunner) hardware() string {
	switch {
	case r.cfg.GPUs != "":
		return "local-nvidia"
	case r.cfg.AMDGPUs != "":
		return "local-amd"
	}
	return "local-cpu"
}

func shortID(id string) string { return id[:min(12, len(id))] }

func containerName(sub, sha string) string {
	var suffix [3]byte
	_, _ = rand.Read(suffix[:])
	return fmt.Sprintf("huggingfox-space-%s-%s-%x", sub, sha[:7], suffix)
}

func (r *dockerRunner) start(ctx context.Context, j *job) (instance, error) {
	has := func(name string) bool {
		_, err := os.Stat(filepath.Join(j.dir, name))
		return err == nil
	}
	port, dockerfile, extra := 7860, "", map[string][]byte{}
	if j.card.SDK == "docker" {
		if !has("Dockerfile") {
			return instance{}, atStage(StageConfigError, errors.New("a docker Space needs a Dockerfile"))
		}
		port = j.card.AppPort
	} else {
		dockerfile = ".huggingfox.Dockerfile"
		needsGit := false
		for _, name := range []string{"requirements.txt", "pre-requirements.txt"} {
			if data, err := os.ReadFile(filepath.Join(j.dir, name)); err == nil && strings.Contains(string(data), "git+") {
				needsGit = true
			}
		}
		extra[dockerfile] = []byte(j.card.dockerfile(has, needsGit))
		fmt.Fprintf(j.log, "Generated %s for sdk %s %s:\n%s\n", dockerfile, j.card.SDK, j.card.SDKVersion, extra[dockerfile])
	}

	tag := "huggingfox-space-" + j.sub + ":" + j.sha[:12]
	fmt.Fprintf(j.log, "Building %s\n", tag)
	pr, pw := io.Pipe()
	go func() { pw.CloseWithError(tarDir(pw, j.dir, extra)) }()
	err := r.docker.Build(ctx, pr, tag, dockerfile, r.cfg.BuildNetwork, r.cfg.BuildArgs, j.log)
	pr.Close()
	if err != nil {
		return instance{}, atStage(StageBuildError, err)
	}
	for _, mt := range j.mounts {
		fmt.Fprintf(j.log, "Mounting %s %s@%s at %s\n", mt.Type, mt.ID, mt.Revision, mountPoint(mt))
	}

	if err := r.stop(ctx, j.id); err != nil {
		fmt.Fprintf(j.log, "Could not remove the previous container: %v\n", err)
	}
	ns, repo, _ := strings.Cut(j.id, "/")
	spec := containerSpec{
		Name:  containerName(j.sub, j.sha),
		Image: tag,
		Env: []string{
			"HF_ENDPOINT=" + r.cfg.HubURL,
			"SPACE_ID=" + j.id,
			"SPACE_AUTHOR_NAME=" + ns,
			"SPACE_REPO_NAME=" + repo,
			"SPACE_HOST=" + strings.TrimPrefix(strings.TrimPrefix(r.host(j.sub), "https://"), "http://"),
			"PORT=" + strconv.Itoa(port),
		},
		Labels:  map[string]string{labelSpace: j.id, labelPort: strconv.Itoa(port), labelSHA: j.sha},
		Network: r.cfg.Network,
		GPUs:    r.cfg.GPUs,
		AMDGPUs: r.cfg.AMDGPUs,
	}
	var img imageConfig
	if len(j.mounts) > 0 || r.cfg.CUDAShim {
		if img, err = r.docker.ImageConfig(ctx, tag); err != nil {
			return instance{}, atStage(StageRuntimeError, err)
		}
	}
	spec.Env = append(spec.Env, r.cfg.ExtraEnv...)
	if r.cfg.CUDAShim {
		pythonPath := shimDir
		for _, kv := range img.Env {
			if v, ok := strings.CutPrefix(kv, "PYTHONPATH="); ok && v != "" {
				pythonPath += ":" + v
			}
		}
		spec.Env = append(spec.Env, "PYTHONPATH="+pythonPath)
	}
	if len(j.mounts) > 0 {
		raw, _ := json.Marshal(j.mounts)
		spec.Entrypoint = []string{toolsDir + "/huggingfox", "space-entrypoint", "--"}
		spec.Cmd = append(append([]string{}, img.Entrypoint...), img.Cmd...)
		spec.User = "0:0"
		spec.Fuse = true
		spec.Env = append(spec.Env, envMounts+"="+string(raw), envHub+"="+r.cfg.HubURL, envUser+"="+img.User, "HF_HUB_CACHE="+hubCache)
	}
	cid, err := r.docker.Create(ctx, spec)
	if err != nil {
		return instance{}, atStage(StageRuntimeError, err)
	}
	if len(j.mounts) > 0 || r.cfg.CUDAShim {
		pr, pw := io.Pipe()
		go func() { pw.CloseWithError(r.toolsArchive(pw, len(j.mounts) > 0, r.cfg.CUDAShim)) }()
		err := r.docker.CopyTo(ctx, cid, "/", pr)
		pr.Close()
		if err != nil {
			return instance{}, atStage(StageRuntimeError, fmt.Errorf("copy tools into the container: %w", err))
		}
	}
	if err := r.docker.Start(ctx, cid); err != nil {
		return instance{}, atStage(StageRuntimeError, err)
	}
	info, err := r.docker.Inspect(ctx, cid, r.cfg.Network)
	if err != nil {
		return instance{}, atStage(StageRuntimeError, err)
	}
	addr := net.JoinHostPort(info.IP, strconv.Itoa(port))
	fmt.Fprintf(j.log, "Started container %s at %s\n", shortID(cid), addr)
	return instance{ref: cid, addr: addr, mounts: j.mounts}, nil
}

func (r *dockerRunner) alive(ctx context.Context, cid string) error {
	st, err := r.docker.Inspect(ctx, cid, r.cfg.Network)
	if err != nil {
		return err
	}
	if st.State.Running {
		return nil
	}
	tail, _ := r.docker.Logs(context.Background(), cid, 20)
	reason := fmt.Sprintf("the app exited with code %d", st.State.ExitCode)
	switch {
	case st.State.OOMKilled:
		reason = "the app ran out of memory and was killed (exit 137): give Docker more memory, or run a smaller model"
	case st.State.ExitCode == 137:
		reason = "the app was killed (exit 137), most often because it ran out of memory: give Docker more memory, or run a smaller model"
	}
	return fmt.Errorf("%s\n%s", reason, strings.TrimSpace(tail))
}

func (r *dockerRunner) logs(ctx context.Context, cid string, tail int) (string, error) {
	return r.docker.Logs(ctx, cid, tail)
}

// stop removes every container of a Space; each start gets a fresh name, so one that resists removal does not block the next.
func (r *dockerRunner) stop(ctx context.Context, id string) error {
	ids, err := r.docker.List(ctx, labelSpace+"="+id)
	if err != nil {
		return err
	}
	var errs []error
	for _, cid := range ids {
		if err := r.docker.Remove(ctx, cid); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// adopt takes over Space containers left running by an earlier process and removes stopped ones.
func (r *dockerRunner) adopt(ctx context.Context) ([]adopted, error) {
	ids, err := r.docker.List(ctx, labelSpace)
	if err != nil {
		return nil, err
	}
	var out []adopted
	for _, cid := range ids {
		info, err := r.docker.Inspect(ctx, cid, r.cfg.Network)
		if err != nil {
			continue
		}
		id := info.Config.Labels[labelSpace]
		port, _ := strconv.Atoi(info.Config.Labels[labelPort])
		if !info.State.Running || id == "" || port == 0 || info.IP == "" {
			_ = r.docker.Remove(ctx, cid)
			continue
		}
		out = append(out, adopted{id: id, sha: info.Config.Labels[labelSHA], instance: instance{ref: cid, addr: net.JoinHostPort(info.IP, strconv.Itoa(port))}})
	}
	return out, nil
}

// toolsArchive packs what a container gets under /.hfx: the mount tools when it mounts, the CUDA shim when on.
func (r *dockerRunner) toolsArchive(w io.Writer, mountTools, shim bool) error {
	tw := tar.NewWriter(w)
	dir := strings.TrimPrefix(toolsDir, "/")
	if err := tw.WriteHeader(&tar.Header{Name: dir + "/", Typeflag: tar.TypeDir, Mode: 0o755}); err != nil {
		return err
	}
	if mountTools {
		for name, src := range map[string]string{"huggingfox": r.cfg.Entrypoint, "hf-mount-fuse": r.cfg.HFMount} {
			f, err := os.Open(src)
			if err != nil {
				return err
			}
			fi, err := f.Stat()
			if err != nil {
				f.Close()
				return err
			}
			if err := tw.WriteHeader(&tar.Header{Name: dir + "/" + name, Mode: 0o755, Size: fi.Size()}); err != nil {
				f.Close()
				return err
			}
			_, err = io.Copy(tw, f)
			f.Close()
			if err != nil {
				return err
			}
		}
	}
	if shim {
		py := strings.TrimPrefix(shimDir, "/")
		if err := tw.WriteHeader(&tar.Header{Name: py + "/", Typeflag: tar.TypeDir, Mode: 0o755}); err != nil {
			return err
		}
		if err := tw.WriteHeader(&tar.Header{Name: py + "/sitecustomize.py", Mode: 0o644, Size: int64(len(cudaShim))}); err != nil {
			return err
		}
		if _, err := tw.Write(cudaShim); err != nil {
			return err
		}
	}
	return tw.Close()
}
