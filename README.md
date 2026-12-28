# unitune
A lightweight tool for deploying and managing infrastructure for finetuning models on Kubernetes


## Deploy an app

Create the cluster once with `unitune configure`. Run it again after an update, so an existing cluster can run apps.
Then, in a folder with a `Dockerfile`:

```bash
unitune deploy --cpu 500 --memory 512 --max-scale 5
```

This builds the image, runs it and prints a public URL such as `http://my-app.unitune-apps.1.2.3.4.sslip.io`.
The app is named after the folder. Deploying the same name again updates that app at the same URL.

| Option | Default | Meaning |
|---|---|---|
| `--cpu` | `100` | CPU per copy, in thousandths (1000 = 1 CPU) |
| `--memory` | `200` | Memory per copy, in MiB |
| `--min-scale`, `--max-scale` | `0`, `3` | Fewest and most copies |
| `--concurrency` | `100` | Requests one copy handles at the same time |
| `--port` | `EXPOSE`, else `80` | Port the app listens on |
| `--dockerfile` | `Dockerfile` in the build context | Must be inside the build context |
| `--build-context` | `.` | Folder to build |
| `--config-file` | | YAML file with the settings below, which wins over flags |
| `--timeout` | `1h` | Longest time the build may take |
| `--dry-run` | | Print the Kubernetes YAML and stop |

```yaml
# unitune deploy --config-file app.yaml
name: my-app
cpu: 500
memory: 512
min_scale: 0
max_scale: 5
concurrency: 50
port: 8080
dockerfile: ./Dockerfile
build_context: .
readiness: # the app gets requests once this answers
  httpGet:
    path: /health
```

Good to know:

- Anyone with the URL can use the app, over plain HTTP.
- An idle app stops. The next request waits while it starts, which can take a minute or two if it needs a new machine. `--min-scale 1` avoids that, but keeps a machine running.
- A request can take at most 5 minutes.
- If a new version fails to start, the previous one keeps serving.
- The URLs rely on [sslip.io](https://sslip.io), a public DNS service.
- The load balancer that all apps share costs money even without apps.
