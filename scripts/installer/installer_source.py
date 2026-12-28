"""Reproduce an existing Installer Compose invocation without sourcing a shell file."""
import os
from pathlib import Path
import re
import stat

from installer_host import absent, file_sha, need, sha, trusted

LABEL = "com.docker.compose."
ENV_FILE = LABEL + "project.environment_file"
NAMES = ("manager", "provisioner")


def image_tag(current):
    tags = set()
    for service in NAMES:
        match = re.fullmatch("supabase-" + service + r":([A-Za-z0-9_][A-Za-z0-9_.-]{0,127})",
                             current[service]["Config"]["Image"])
        need(match, "Installer image must be a local tagged reference")
        tags.add(match[1])
    need(len(tags) == 1, "Manager and Provisioner tags disagree")
    return tags.pop()


def origin(current):
    def read(c):
        labels = c["Config"]["Labels"]
        return dict(files=labels[LABEL+"project.config_files"].split(","),
                    directory=labels[LABEL+"project.working_dir"], envFile=labels.get(ENV_FILE,""))
    source = read(current["manager"])
    need(source == read(current["provisioner"]), "Installer services have different Compose inputs")
    return source


def external(value):
    # Compose also accepts multiple files, which have order-dependent precedence.
    # Do not guess the order, follow a symlink, or search a different directory.
    need(isinstance(value, str) and value.startswith("/") and str(Path(value)) == value and
         not any(ch in value for ch in ",\0\n\r"), "ambiguous Compose environment file")
    return trusted(value, private=True)


def legacy_bytes(base, expected):
    # Group-writable deploy files from earlier git archives are never passed
    # to Compose. Compare original bytes with a separately reviewed, trusted
    # copy. Only the copy may be used as an executable Compose definition.
    directory = Path(base["directory"])
    source = directory/"docker-compose.yml"
    need(base["files"] == [str(source)] and directory.is_absolute() and
         directory.resolve(strict=True) == directory and str(directory) == base["directory"] and
         stat.S_ISDIR(directory.lstat().st_mode) and base["envFile"] and absent(directory/".env"),
         "unexpected legacy Compose layout")
    trusted(directory.parent, directory=True)
    for p in (directory,source):
        st = p.lstat()
        need(st.st_uid == 0 and st.st_gid == 0 and not st.st_mode & 0o002 and
             not st.st_mode & 0o7000, "invalid legacy archive owner or mode")
    fd = os.open(source,os.O_RDONLY|os.O_NOFOLLOW|os.O_NONBLOCK)
    try:
        info = os.fstat(fd)
        need(stat.S_ISREG(info.st_mode) and info.st_nlink == 1 and 0 < info.st_size <= 1048576 and
             sha(os.read(fd,1048577)) == expected and os.path.samestat(info,source.lstat()),
             "legacy Compose file differs from reviewed release")
        return [info.st_ino,info.st_dev,info.st_mode,directory.lstat().st_mode,expected]
    finally:
        os.close(fd)


class Inputs:
    def __init__(self, current, original=None, replay=None):
        self.base = original if original else origin(current)
        self.tag = image_tag(current)
        self.env_label = self.base["envFile"]
        self.env = external(self.env_label) if self.env_label else None
        self.replay = replay
        if replay is not None:
            need(set(replay) == {"file","sha256"} and
                 re.fullmatch("[0-9a-f]{64}",replay["sha256"]), "invalid trusted source pin")
            self.files = [trusted(replay["file"])]
            self.cwd = self.files[0].parent
            need(self.files[0].name == "docker-compose.yml" and str(self.cwd) != self.base["directory"]
                 and self.env and absent(self.cwd/".env"), "separate clean replay directory required")
        else:
            self.cwd = trusted(self.base["directory"],directory=True)
            self.files = [trusted(name) for name in self.base["files"]]
        need(self.files and len(set(self.files)) == len(self.files), "missing or repeated Compose inputs")
        self.before = self.snapshot()

    def snapshot(self):
        trusted(self.cwd,directory=True)
        files = [file_sha(trusted(p)) for p in self.files]
        local = self.cwd/".env"
        env = self.env or (None if absent(local) else local)
        need(not self.env or self.env == local or absent(local),
             "unexpected second Compose environment file")
        env_hash = file_sha(trusted(env,private=True)) if env else None
        source = None
        if self.replay is not None:
            need(files == [self.replay["sha256"]], "trusted copy differs from release")
            source = legacy_bytes(self.base,files[0])
        return dict(paths=list(map(str,self.files)),files=files,directory=str(self.cwd),source=source,
                    envFile=self.env_label,env=env_hash,tag=self.tag)

    def arguments(self, project, overlay):
        need(self.snapshot() == self.before, "Compose inputs changed")
        cmd = ["compose","--project-directory",str(self.cwd),"-p",project]
        if self.env:
            cmd.extend(["--env-file",str(self.env)])
        for path in self.files + ([overlay] if overlay else []):
            cmd.extend(["-f",str(path)])
        # An older installation may have set the tag only on its command
        # line. It is the sole replayed shell variable. Both original image
        # IDs, service hashes and the full container environment must agree.
        settings = dict(PATH=os.environ["PATH"], HOME="/root", LC_ALL="C", MANAGER_IMAGE_TAG=self.tag)
        return cmd, settings

    def labels_match(self, labels, overlay, allow_replayed):
        if labels.get(ENV_FILE,"") != self.env_label:
            return False
        pair = (labels[LABEL+"project.working_dir"],labels[LABEL+"project.config_files"])
        old = (self.base["directory"],",".join(self.base["files"]))
        new = (str(self.cwd),",".join(map(str,self.files+([overlay] if overlay else []))))
        return pair == new if overlay else pair == old or (allow_replayed and pair == new)
