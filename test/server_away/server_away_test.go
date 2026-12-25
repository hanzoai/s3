//go:build unix

// Package server_away runs a master, three volume servers and a filer with the
// S3 gateway as real processes, stops one volume server without letting it say
// goodbye, and counts the uploads that fail while it is away.
package server_away

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"hanzo.ai/s3/test/testutil"
)

const (
	writers = 8
	away    = 60 * time.Second
	// inFlight bounds the wait of an upload that was on its way to the server
	// when it stopped; settled is when the master has long given it up.
	inFlight = 45 * time.Second
	settled  = 40 * time.Second
)

type cluster struct {
	t        *testing.T
	dir      string
	bin      string
	security string
}

func (c *cluster) start(name string, args ...string) *exec.Cmd {
	c.t.Helper()
	dir := filepath.Join(c.dir, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		c.t.Fatal(err)
	}
	log, err := os.Create(filepath.Join(dir, "log"))
	if err != nil {
		c.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "security.toml"), []byte(c.security), 0o600); err != nil {
		c.t.Fatal(err)
	}
	cmd := exec.Command(c.bin, args...)
	cmd.Dir = dir
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		c.t.Fatal(err)
	}
	c.t.Cleanup(func() {
		cmd.Process.Signal(syscall.SIGCONT)
		cmd.Process.Kill()
		cmd.Wait()
		log.Close()
		if c.t.Failed() {
			out, _ := os.ReadFile(log.Name())
			lines := strings.Split(string(out), "\n")
			c.t.Logf("--- %s\n%s", name, strings.Join(lines[max(0, len(lines)-40):], "\n"))
		}
	})
	return cmd
}

func TestUploadsGoOnWhileOneServerIsSilent(t *testing.T) {
	if testing.Short() {
		t.Skip("starts a cluster and waits for a minute")
	}
	c := &cluster{t: t, dir: t.TempDir()}
	c.bin = filepath.Join(c.dir, "s3")
	c.security = mintMesh(t)
	if out, err := exec.Command("go", "build", "-o", c.bin, "hanzo.ai/s3/s3").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}

	// master, three volume servers, filer, s3. Each serves gRPC on its port+10000.
	ports, err := testutil.AllocateMiniPorts(6)
	if err != nil {
		t.Fatal(err)
	}
	port := func(i int) (string, string) { return fmt.Sprint(ports[i]), fmt.Sprint(ports[i] + 10000) }
	mp, mg := port(0)
	master := "127.0.0.1:" + mp + "." + mg

	c.start("master", "master", "-ip=127.0.0.1", "-port="+mp, "-port.grpc="+mg,
		"-mdir=.", "-peers=none", "-defaultReplication=001", "-volumeSizeLimitMB=100")
	var servers []*exec.Cmd
	for i := 1; i <= 3; i++ {
		p, g := port(i)
		servers = append(servers, c.start(fmt.Sprintf("volume%d", i), "volume", "-ip=127.0.0.1",
			"-port="+p, "-port.grpc="+g, "-master="+master, "-dir=.", "-max=50"))
	}
	fp, fg := port(4)
	sp, sg := port(5)
	c.start("filer", "filer", "-ip=127.0.0.1", "-port="+fp, "-port.grpc="+fg, "-master="+master,
		"-defaultStoreDir=.", "-s3", "-s3.port="+sp, "-s3.port.grpc="+sg)

	s3 := "http://127.0.0.1:" + sp
	client := &http.Client{Timeout: 2 * time.Minute}
	put := func(path string, body []byte) error {
		req, err := http.NewRequest(http.MethodPut, s3+path, bytes.NewReader(body))
		if err != nil {
			return err
		}
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if out, _ := io.ReadAll(resp.Body); resp.StatusCode/100 != 2 {
			return fmt.Errorf("%s: %s", resp.Status, out)
		}
		return nil
	}

	body := bytes.Repeat([]byte("s3"), 32<<10)
	ready := time.Now().Add(time.Minute)
	for {
		err := put("/away", nil)
		if err == nil {
			err = put("/away/first", body)
		}
		if err == nil {
			break
		}
		if time.Now().After(ready) {
			t.Fatalf("cluster not ready: %v", err)
		}
		time.Sleep(500 * time.Millisecond)
	}
	// let every server report its volumes
	time.Sleep(6 * time.Second)

	type result struct {
		began, took time.Duration
		err         error
	}
	var (
		mu      sync.Mutex
		results []result
		wg      sync.WaitGroup
	)
	if err := servers[2].Process.Signal(syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	stopped := time.Now()
	for w := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := 0; time.Since(stopped) < away; n++ {
				began := time.Since(stopped)
				err := put(fmt.Sprintf("/away/%d-%d", w, n), body)
				mu.Lock()
				results = append(results, result{began, time.Since(stopped) - began, err})
				mu.Unlock()
				time.Sleep(200 * time.Millisecond)
			}
		}()
	}
	wg.Wait()

	var failed, late, slow, waited int
	var worst, lastWaited time.Duration
	var sample error
	for _, r := range results {
		worst = max(worst, r.took)
		if r.took > 5*time.Second {
			waited++
			lastWaited = max(lastWaited, r.began)
		}
		if r.took > inFlight {
			slow++
		}
		if r.err != nil {
			failed++
			sample = r.err
			if r.began > settled {
				late++
			}
		}
	}
	t.Logf("server silent for %v: %d uploads, %d failed, slowest %v", away, len(results), failed, worst.Round(time.Millisecond))
	t.Logf("%d uploads took over 5s, the last of them begun %v after the server stopped", waited, lastWaited.Round(time.Millisecond))
	if failed > 0 {
		t.Errorf("%d of %d uploads failed (%d begun after %v), one with: %v", failed, len(results), late, settled, sample)
	}
	if slow > 0 {
		t.Errorf("%d uploads took more than %v", slow, inFlight)
	}

	if err := servers[2].Process.Signal(syscall.SIGCONT); err != nil {
		t.Fatal(err)
	}
	back := time.Now()
	for n := range 100 {
		if err := put(fmt.Sprintf("/away/back-%d", n), body); err != nil {
			t.Errorf("upload after the server came back: %v", err)
			break
		}
	}
	t.Logf("100 uploads after the server came back: %v", time.Since(back).Round(time.Millisecond))
}
