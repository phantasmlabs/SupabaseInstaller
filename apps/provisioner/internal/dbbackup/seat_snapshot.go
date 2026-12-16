package dbbackup

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"supabase-manager/internal/contracts"
	"supabase-manager/internal/hapgprimary"
)

type SeatReceipt struct {
	Server string `json:"serverId"`
	Seat   string `json:"seat"`
	System string `json:"systemId"`
	SHA256 string `json:"sha256"`
	Bytes  int64  `json:"bytes"`
}

var seatNames = [3]string{"workspace", "data", "config"}

type stoppedSeat func(context.Context, contracts.HAPurgeRequest, func(string, string, string) error) error

func seatBinding(q contracts.HAPurgeRequest) string {
	raw, _ := json.Marshal(q)
	digest := sha256.Sum256(raw)
	return "ha-seat/v1/" + hex.EncodeToString(digest[:])
}

func checkStoppedData(ctx context.Context, paths [3]string, system string) error {
	for _, p := range []string{filepath.Join(paths[0], "etcd/member/snap/db"), filepath.Join(paths[1], "global/pg_control"), filepath.Join(paths[2], "pgsodium_root.key")} {
		info, e := os.Lstat(p)
		if e != nil || !info.Mode().IsRegular() || info.Size() == 0 {
			return ErrVerification
		}
	}
	if _, e := os.Lstat(filepath.Join(paths[1], "postmaster.pid")); !errors.Is(e, os.ErrNotExist) {
		return ErrSource
	}
	version, e := os.ReadFile(filepath.Join(paths[1], "PG_VERSION"))
	if e != nil || strings.TrimSpace(string(version)) != "17" {
		return ErrVerification
	}
	cmd := exec.CommandContext(ctx, "/usr/lib/postgresql/17/bin/pg_controldata", paths[1])
	cmd.Env = []string{"LC_ALL=C"}
	raw, e := cmd.CombinedOutput()
	if e != nil || strings.Contains(string(raw), "WARNING") {
		return ErrVerification
	}
	id, state := "", ""
	for _, line := range strings.Split(string(raw), "\n") {
		field, value, _ := strings.Cut(line, ":")
		switch field {
		case "Database system identifier":
			id = strings.TrimSpace(value)
		case "Database cluster state":
			state = strings.TrimSpace(value)
		}
	}
	if id != system || state != "shut down" && state != "shut down in recovery" {
		return ErrVerification
	}
	return nil
}

func BackupSeat(ctx context.Context, runner hapgprimary.Runner, q contracts.HAPurgeRequest, keyFile, target string) (SeatReceipt, error) {
	return backupSeat(ctx, runner.WithStoppedSeat, q, keyFile, target, checkStoppedData)
}

type checkSeat func(context.Context, [3]string, string) error

func backupSeat(ctx context.Context, read stoppedSeat, q contracts.HAPurgeRequest, keyFile, target string, check checkSeat) (SeatReceipt, error) {
	var empty SeatReceipt
	if !q.Valid() || q.Action != "probe" || !canonicalTarget(target) {
		return empty, errInvalid
	}
	key, e := readKeys(keyFile)
	if e != nil {
		return empty, ErrStorage
	}
	parent := filepath.Dir(target)
	if actual, e := filepath.EvalSymlinks(parent); e != nil || actual != parent {
		return empty, ErrStorage
	}
	if _, e := os.Lstat(target); !errors.Is(e, os.ErrNotExist) {
		return empty, ErrStorage
	}
	var temp string
	defer func() {
		if temp != "" {
			_ = os.Remove(temp)
		}
	}()
	hash := sha256.New()
	var size int64
	e = read(ctx, q, func(work, data, config string) error {
		paths := [3]string{work, data, config}
		for _, dir := range paths {
			if real, e := filepath.EvalSymlinks(dir); e != nil || real != dir || target == dir || strings.HasPrefix(target, dir+"/") {
				return ErrStorage
			}
		}
		if check(ctx, paths, q.SystemID) != nil {
			return ErrSource
		}
		file, e := os.CreateTemp(parent, ".ha-seat-")
		if e != nil {
			return ErrStorage
		}
		temp = file.Name()
		defer file.Close()
		err := key.writeArchive(io.MultiWriter(file, hash), seatBinding(q), func(out io.Writer) error {
			tw := tar.NewWriter(out)
			for i, path := range paths {
				if e := archiveSeatTree(ctx, tw, path, seatNames[i]); e != nil {
					return e
				}
			}
			return tw.Close()
		})
		if err != nil || file.Sync() != nil || check(ctx, paths, q.SystemID) != nil {
			return ErrVerification
		}
		size, e = file.Seek(0, io.SeekCurrent)
		if e != nil || size <= 0 || file.Close() != nil {
			return ErrStorage
		}
		return nil
	})
	if e != nil || size <= 0 || ctx.Err() != nil {
		return empty, ErrVerification
	}
	if publishPoint(temp, target) != nil || syncDir(parent) != nil {
		return empty, ErrStorage
	}
	return SeatReceipt{q.Workspace.ServerID, q.Workspace.Seat, q.SystemID, hex.EncodeToString(hash.Sum(nil)), size}, nil
}

func archiveSeatTree(ctx context.Context, tw *tar.Writer, dir, base string) error {
	root, e := os.OpenRoot(dir)
	if e != nil {
		return e
	}
	defer root.Close()
	return fs.WalkDir(root.FS(), ".", func(path string, d fs.DirEntry, e error) error {
		if e != nil || ctx.Err() != nil {
			return ErrStorage
		}
		info, e := d.Info()
		if e != nil || !info.IsDir() && !info.Mode().IsRegular() || !validPointPath(filepath.Join(base, path)) {
			return ErrSource
		}
		h, e := tar.FileInfoHeader(info, "")
		if e != nil {
			return e
		}
		h.Name = filepath.Join(base, path)
		if e := tw.WriteHeader(h); e != nil {
			return e
		}
		if info.IsDir() {
			return nil
		}
		if info.Sys().(*syscall.Stat_t).Nlink != 1 {
			return ErrSource
		}
		file, e := root.Open(path)
		if e != nil {
			return e
		}
		defer file.Close()
		opened, e := file.Stat()
		if e != nil || !os.SameFile(opened, info) {
			return ErrSource
		}
		if _, e := io.CopyN(tw, pointReader{ctx, file}, info.Size()); e != nil {
			return e
		}
		after, e := file.Stat()
		if e != nil || after.Size() != info.Size() || after.ModTime() != info.ModTime() {
			return ErrSource
		}
		return nil
	})
}

func RestoreSeat(ctx context.Context, q contracts.HAPurgeRequest, keyFile, source, pin, target string) (SeatReceipt, error) {
	return restoreSeat(ctx, q, keyFile, source, pin, target, checkStoppedData)
}

func restoreSeat(ctx context.Context, q contracts.HAPurgeRequest, keyFile, source, pin, target string, check checkSeat) (SeatReceipt, error) {
	var empty SeatReceipt
	if !q.Valid() || q.Action != "probe" || !canonicalTarget(source) || !canonicalTarget(target) || len(pin) != 64 {
		return empty, errInvalid
	}
	key, e := readKeys(keyFile)
	if e != nil {
		return empty, ErrStorage
	}
	parent := filepath.Dir(target)
	if real, e := filepath.EvalSymlinks(parent); e != nil || real != parent {
		return empty, ErrStorage
	}
	if _, e := os.Lstat(target); !errors.Is(e, os.ErrNotExist) {
		return empty, ErrStorage
	}
	st, e := os.Lstat(source)
	if e != nil || !st.Mode().IsRegular() || st.Size() < 1 {
		return empty, ErrStorage
	}
	f, e := os.Open(source)
	if e != nil {
		return empty, ErrStorage
	}
	defer f.Close()
	stage, e := os.MkdirTemp(parent, ".restore-seat-")
	if e != nil {
		return empty, ErrStorage
	}
	defer os.RemoveAll(stage)
	paths := [3]string{}
	for i, name := range seatNames {
		paths[i] = filepath.Join(stage, name)
	}
	err := key.withSealedFile(f, st.Size(), pin, seatBinding(q), func(input io.Reader) error {
		tr := tar.NewReader(input)
		for {
			h, e := tr.Next()
			if e == io.EOF {
				return nil
			}
			if e != nil || ctx.Err() != nil || !validPointPath(h.Name) {
				return ErrVerification
			}
			first, _, _ := strings.Cut(h.Name, "/")
			if first != "workspace" && first != "data" && first != "config" {
				return ErrVerification
			}
			p := filepath.Join(stage, h.Name)
			switch h.Typeflag {
			case tar.TypeDir:
				if os.Mkdir(p, 0700) != nil {
					return ErrStorage
				}
			case tar.TypeReg:
				file, e := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
				if e != nil {
					return ErrStorage
				}
				_, e = io.CopyN(file, pointReader{ctx, tr}, h.Size)
				if errors.Join(e, file.Sync(), file.Close()) != nil {
					return ErrStorage
				}
			default:
				return ErrVerification
			}
		}
	})
	if err != nil || ctx.Err() != nil || check(ctx, paths, q.SystemID) != nil {
		return empty, ErrVerification
	}
	if syncDir(stage) != nil || publishPoint(stage, target) != nil || syncDir(parent) != nil {
		return empty, ErrStorage
	}
	return SeatReceipt{q.Workspace.ServerID, q.Workspace.Seat, q.SystemID, pin, st.Size()}, nil
}
