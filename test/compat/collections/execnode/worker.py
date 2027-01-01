"""不經 podman 執行 `ansible-runner worker`：這個容器本身就是 execution environment。

playcue 一律要求 ansible-runner 以 podman 在 EE 中執行（ADR 0050），CI 的容器沒有 privileged，不能執行 podman。
這裡去掉容器的參數，並以 /runner 為 private data dir，與在 EE 中執行時的路徑相同（AWX 的 container group 也是這樣執行）。
/runner 只有一個，所以同一時間只執行一個工作（--execution-nodes exec=1）。
"""

import fcntl
import os
import shutil
import sys

from ansible_runner import __main__ as cli
from ansible_runner.streaming import Worker

ROOT = "/runner"
CONTAINER_ARGS = (
    "process_isolation",
    "process_isolation_executable",
    "container_image",
    "container_options",
    "container_auth_data",
)


def without_container(update_paths):
    def wrapper(self, kwargs):
        if kwargs.get("process_isolation_executable") != "podman":
            sys.exit("the job does not ask for an execution environment")
        return update_paths(self, {k: v for k, v in kwargs.items() if k not in CONTAINER_ARGS})

    return wrapper


lock = open("/tmp/worker.lock", "w")
fcntl.flock(lock, fcntl.LOCK_EX)
for entry in os.scandir(ROOT):
    if entry.is_dir(follow_symlinks=False):
        shutil.rmtree(entry.path)
    else:
        os.unlink(entry.path)

Worker.update_paths = without_container(Worker.update_paths)
sys.argv = ["ansible-runner", "worker", "--private-data-dir", ROOT]
sys.exit(cli.main())
