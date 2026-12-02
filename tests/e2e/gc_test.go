//go:build e2e

package e2e

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// gcSection: devvm gc deletes a stale image and an unused tool image,
// keeping base and a VM named like an image; devvm space lists them and
// changes nothing; gc --orphans forgets a VM limactl deleted.
func gcSection(s *S) {
	s.Section("gc")
	// A folder named img-*: its VM is named like an image (devvm-img-keep-<hash>), and isn't one.
	var vm, kg string
	g, err := s.NewProject("img-keep")
	if err == nil {
		vm, _, _ = s.Launch(g, "exit", "--network", "open")
	}
	if k, ok := strings.CutPrefix(s.Paths.State(vm)["chain"], "base="); ok && IsHex(k) {
		kg = k
	}
	gfix, _ := s.Layer("e2egc.sh", "#!/bin/bash\necho gc\n")
	s.Check("a fixture layer, edited after its build, is stale", func() error {
		if _, err := s.Devvm("", "build", "e2egc"); err != nil {
			return err
		}
		if err := AppendFile(gfix, "# edited\n"); err != nil {
			return err
		}
		r, err := s.Devvm("", "images")
		if err != nil {
			return err
		}
		if !Matches(r.Stdout, `^e2egc .* stale `) {
			return errors.New("devvm images doesn't show e2egc stale")
		}
		return nil
	})
	s.Own("e2egc")
	var ko string
	if keys := s.Paths.KeysOf("e2egc"); len(keys) > 0 {
		ko = keys[0]
	}
	// An old tool image no VM lists: unused only once there's a tools lock.
	old := filepath.Join(s.Paths.Share, "node-0.0.1-000000000000.erofs")
	lock := Exists(s.Paths.ToolLock)
	if lock {
		_ = os.WriteFile(old, nil, 0o600)
		_ = os.WriteFile(old+".json", []byte(`{"sha256": "x", "libc": "gnu", "backend": "lima"}`+"\n"), 0o600)
	}
	s.Check("gc deletes the stale image and its record; base and the img-* project VM stay", func() error {
		if vm == "" || kg == "" || ko == "" {
			return errNo
		}
		if _, err := s.Devvm("", "gc", "--force"); err != nil {
			return err
		}
		switch {
		case s.Status("devvm-img-"+ko) != "" || Exists(filepath.Join(s.Paths.Images, ko)):
			return errors.New("the stale image or its record is still there")
		case s.Status("devvm-img-"+kg) != "Stopped" || !Exists(filepath.Join(s.Paths.Images, kg, "record.json")):
			return errors.New("base or its record is gone")
		case s.Status(vm) != "Running":
			return errors.New(vm + " isn't running")
		}
		return nil
	})
	if lock {
		s.Check("gc deletes a tool image no VM uses, with its record", func() error {
			if Exists(old) || Exists(old+".json") {
				return errors.New("the old tool image or its record is still there")
			}
			return nil
		})
	} else {
		s.Skip("gc deletes a tool image no VM uses, with its record", "no tools lock yet")
	}
	s.Check("space lists the Lima VM and images, and changes nothing", func() error {
		r, err := s.Devvm("", "space")
		if err != nil {
			return err
		}
		if !Matches(r.Stdout, `^VMs +[0-9]+ `) || !Matches(r.Stdout, `^images +[0-9]+ `) {
			return errors.New("devvm space lists no VMs or images")
		}
		if s.Status(vm) != "Running" || !Exists(filepath.Join(s.Paths.VMDir(vm), "vm.json")) {
			return errors.New(vm + " changed")
		}
		return nil
	})
	gcSlim(s, vm)
	// The img-* VM deleted outside devvm, its state an hour old: gc --orphans forgets what devvm kept.
	_, _ = s.Limactl("delete", "-f", vm)
	then := time.Date(2020, 1, 1, 0, 0, 0, 0, time.Local)
	_ = os.Chtimes(filepath.Join(s.Paths.VMDir(vm), "vm.json"), then, then)
	s.Check("gc --orphans forgets a VM limactl deleted, and nothing of base's", func() error {
		if vm == "" || kg == "" {
			return errNo
		}
		r, err := s.Devvm("", "gc", "--orphans", "--force")
		if err != nil {
			return err
		}
		switch {
		case !strings.Contains(r.Out, s.Msg("forgot_orphan", "vm="+vm)):
			return errors.New("gc didn't say it forgot " + vm)
		case Exists(s.Paths.VMDir(vm)):
			return errors.New(vm + "'s folder is still there")
		case s.Status("devvm-img-"+kg) != "Stopped" || !Exists(filepath.Join(s.Paths.Images, kg, "record.json")):
			return errors.New("base or its record is gone")
		}
		return nil
	})
	_ = os.Remove(gfix)
	_ = os.Remove(old)
	_ = os.Remove(old + ".json")
	_, _ = s.Devvm(g, "rm", "--force", "--no-export")
}

// gcSlim: devvm gc beside a slim VM and a legacy one (DEVVM_LAYOUT=legacy,
// as a VM an older devvm made), the section's own VM running: gc deletes
// a kernel bundle no VM boots, an hour old, and keeps the current one,
// which the slim VM boots; gc --orphans deletes a slim disk no instance
// names and keeps the VM's own; the slim base can't be deleted while the
// VM boots its root (image_in_use); and the slim and legacy VMs start
// again after each, the other VM running throughout. The legacy base is
// stale to gc, as new VMs get the slim base: on macOS gc deletes it, and
// the legacy VM, a clone of its disk, still starts; on Linux it stays, as
// the legacy VM's disk is an overlay of it.
func gcSlim(s *S, other string) {
	env := []string{"DEVVM_MESSAGES=names"}
	devvm := func(dir string, args ...string) (Res, error) {
		return s.Run(Cmd{Args: append([]string{s.sb.devvm}, args...), Dir: dir, Env: env})
	}
	legacyEnv := []string{"DEVVM_LAYOUT=legacy", "DEVVM_MESSAGES=names"}
	dir, err := s.NewProject("gc-slim")
	ldir, lerr := s.NewProject("gc-legacy")
	var vm, lvm, base, cur string
	s.Check("a slim VM and a legacy one beside the section's", func() error {
		if err != nil {
			return err
		}
		if lerr != nil {
			return lerr
		}
		if _, err := s.Run(Cmd{Args: []string{s.sb.devvm, "build", "base"}, Env: legacyEnv}); err != nil {
			return err
		}
		var res Res
		lvm, res, err = s.launch(Cmd{Args: []string{s.sb.devvm, "--network", "open"}, Dir: ldir, Stdin: "exit\n", Env: legacyEnv})
		if err != nil {
			return fmt.Errorf("the legacy VM: %w\n%s", err, lastLines(res.Out, 20))
		}
		if _, err := devvm(dir, "build", "base"); err != nil {
			return err
		}
		vm, res, err = s.launch(Cmd{Args: []string{s.sb.devvm, "--network", "open"}, Dir: dir, Stdin: "exit\n", Env: env})
		if err != nil {
			return fmt.Errorf("%w\n%s", err, lastLines(res.Out, 20))
		}
		base = slimKey(s)
		pin := readText(filepath.Join(s.Paths.Images, "kernel.json"))
		if m := regexp.MustCompile(`"current": "([0-9a-f]{12})"`).FindStringSubmatch(pin); m != nil {
			cur = m[1]
		}
		if base == "" || cur == "" {
			return fmt.Errorf("no slim base (%q) or current kernel (%q)", base, cur)
		}
		return nil
	}, Builds())
	defer func() {
		for _, d := range []string{dir, ldir} {
			if d != "" {
				_, _ = s.Devvm(d, "rm", "--force", "--no-export")
			}
		}
	}()
	// starts checks the slim and legacy VMs start again, and the other
	// VM runs.
	starts := func() error {
		for _, v := range []struct {
			what, dir string
			env       []string
		}{{"the slim VM", dir, env}, {"the legacy VM", ldir, legacyEnv}} {
			if _, err := devvm(v.dir, "stop"); err != nil {
				return err
			}
			if _, res, err := s.launch(Cmd{Args: []string{s.sb.devvm}, Dir: v.dir, Stdin: "exit\n", Env: v.env}); err != nil {
				return fmt.Errorf("%s doesn't start again: %w\n%s", v.what, err, lastLines(res.Out, 20))
			}
		}
		if lvm == "" || strings.Contains(readText(filepath.Join(s.Paths.VMDir(lvm), "vm.json")), `"layout"`) {
			return errors.New("the legacy VM isn't legacy")
		}
		if s.Status(other) != "Running" {
			return errors.New(other + " isn't running")
		}
		return nil
	}
	odd := filepath.Join(s.Paths.Images, "kernels", "0bad0bad0bad")
	s.Check("gc deletes a kernel bundle no VM boots and keeps the current one, and the slim VM starts again", func() error {
		if vm == "" {
			return errNo
		}
		if _, err := s.Run(Cmd{Args: []string{"cp", "-R", filepath.Join(s.Paths.Images, "kernels", cur), odd}}); err != nil {
			return err
		}
		then := time.Now().Add(-2 * time.Hour)
		if err := os.Chtimes(odd, then, then); err != nil {
			return err
		}
		r, err := s.DevvmNames("", "gc", "--force")
		switch {
		case err != nil:
			return err
		// The planted one at least: a sandbox can hold older bundles no
		// VM boots, which an earlier run's kernel updates left.
		case !Matches(r.Stdout, `^==> deleted_kernels count=[1-9][0-9]*$`):
			return fmt.Errorf("gc didn't delete the bundle:\n%s", lastLines(r.Out, 10))
		case Exists(odd):
			return errors.New("the bundle no VM boots is still there")
		case !Exists(filepath.Join(s.Paths.Images, "kernels", cur, "kernel")):
			return errors.New("the current bundle is gone")
		case !Exists(filepath.Join(s.Paths.Images, base, "root.erofs")):
			return errors.New("the slim base's root is gone")
		}
		return starts()
	})
	s.Check("the slim base can't be deleted while the VM boots its root", func() error {
		if vm == "" {
			return errNo
		}
		r, err := s.DevvmNames("", "images", "rm", "--force", base)
		if err == nil || !strings.Contains(r.Out, "image_in_use key="+base) || !strings.Contains(r.Out, vm) {
			return fmt.Errorf("images rm wasn't refused (%w):\n%s", err, lastLines(r.Out, 10))
		}
		if !Exists(filepath.Join(s.Paths.Images, base, "root.erofs")) {
			return errors.New("the slim base's root is gone")
		}
		return nil
	})
	unnamed := "devvm-build-0bad0bad-root"
	s.Check("gc --orphans deletes a slim disk no VM names and keeps the VM's own, and the slim VM starts again", func() error {
		if vm == "" {
			return errNo
		}
		if _, err := s.Limactl("disk", "create", unnamed, "--size", "1MiB"); err != nil {
			return err
		}
		own, _ := filepath.Glob(filepath.Join(s.sb.lima, "_disks", "devvm-*"))
		r, err := s.DevvmNames("", "gc", "--orphans", "--force")
		switch {
		case err != nil:
			return err
		case !strings.Contains(r.Stdout, "==> deleted_unnamed_disks count=1"):
			return fmt.Errorf("gc --orphans didn't delete the disk:\n%s", lastLines(r.Out, 10))
		case Exists(filepath.Join(s.sb.lima, "_disks", unnamed)):
			return errors.New("the disk no VM names is still there")
		}
		for _, d := range own {
			if filepath.Base(d) != unnamed && !Exists(d) {
				return errors.New(filepath.Base(d) + ", the VM's own, went")
			}
		}
		return starts()
	})
	_ = os.RemoveAll(odd)
	_, _ = s.Limactl("disk", "delete", "--force", unnamed)
}
