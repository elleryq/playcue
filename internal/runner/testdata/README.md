# runner 測試資料

`*.stream` 是上游 `ansible-runner worker`（2.4.3，社群 EE `quay.io/ansible/awx-ee`）實際的輸出，用來測試 `Process` 能解析真正的 worker 串流。private data dir 在 `pdd/`。

重新產生（在 repo 根目錄）：

```sh
cd internal/runner/testdata
docker run --rm -v "$PWD:/work:Z" -w /work quay.io/ansible/awx-ee:latest sh -c '
  ansible-runner transmit pdd -p hello.yml --ident job1 | ansible-runner worker > worker-successful.stream
  ANSIBLE_RUNNER_KEEPALIVE_SECONDS=1 ansible-runner transmit pdd -p fail.yml --ident job2 \
    | ANSIBLE_RUNNER_KEEPALIVE_SECONDS=1 ansible-runner worker > worker-failed.stream
  printf "{\"kwargs\": {\"ident\": \"job3\", \"playbook\": \"hello.yml\"}}\n{\"zipfile\": 10}\nbm90IGEgemlw{\"eof\": true}\n" \
    | ansible-runner worker > worker-error.stream'
```

| 檔案 | 內容 |
| --- | --- |
| `worker-successful.stream` | `hello.yml` 成功：starting、running、6 個 event、successful、artifacts（rc 為 0）、eof |
| `worker-failed.stream` | `fail.yml` 失敗，含 keepalive：status 為 failed，rc 為 2 |
| `worker-error.stream` | 送出無效的 zip：worker 回報 status error 與 job_explanation，沒有 artifacts |
