# unitune
A lightweight tool for deploying and managing infrastructure for finetuning models on Kubernetes


## Deploy an app

Create the cluster once with `unitune configure`. Run it again after an update, so an existing cluster can run apps.
Then, in a folder with a `Dockerfile`:

```bash
unitune deploy --cpu 500 --memory 512 --max-scale 5
```

This builds the image, runs it and prints its URL, such as `http://my-app.unitune-apps.1.2.3.4.sslip.io`, and the [key](#protected-apps) that requests need.
The app is named after the folder. Deploying the same name again updates that app at the same URL.

| Option | Default | Meaning |
|---|---|---|
| `--cpu` | `100` | CPU per copy, in thousandths (1000 = 1 CPU) |
| `--memory` | `200` | Memory per copy, in MiB |
| `--min-scale`, `--max-scale` | `0`, `3` | Fewest and most copies |
| `--concurrency` | `100` | Requests one copy handles at the same time |
| `--gpus` | `0` | [GPUs](#gpu-machines) per copy, up to 8 |
| `--gpu-type` | `T4` | `T4`, `A10G`, `L4` or `L40S` |
| `--port` | `EXPOSE`, else `80` | Port the app listens on |
| `--dockerfile` | `Dockerfile` in the build context | Must be inside the build context |
| `--build-context` | `.` | Folder to build |
| `--config-file` | | YAML file with the settings below, which wins over flags |
| `--secret` | | [Secret](#secrets) for the build and the app, repeatable |
| `--public` | | Let anyone with the URL use the app, without a [key](#protected-apps) |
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
gpus: 1 # only for an app that needs a GPU: it costs money while the app runs
gpu_type: A10G
nydus: true # only for an app with a GPU, see "Nydus" below
port: 8080
dockerfile: ./Dockerfile
build_context: .
secrets: [hugging-face]
public: false # true lets anyone with the URL use the app
readiness: # the app gets requests once this answers
  httpGet:
    path: /health
```

### Protected apps

An app only answers requests that carry its key. Others get a `401` and do not start an idle app.
The first deploy makes the key and prints it, and later deploys keep it.

```bash
KEY=$(unitune deployment key my-app)       # show the key
curl -H "Authorization: Bearer $KEY" http://my-app.unitune-apps.1.2.3.4.sslip.io
unitune deployment key my-app --new        # replace it, for example because it leaked
unitune deploy --public                    # no key needed
```

- **OpenAI-style clients** send this header by themselves: give them the key as their API key.
- **Without [your own domain](#your-own-domain-with-https)** there is no HTTPS, so the key travels unencrypted. It stops strangers, not someone who can read your traffic.
- **`--public`** belongs in every deploy of a public app, or in its config file. A deploy without it protects the app again.
- **Websites** need `--public`, as a browser does not send the key. So do apps that use the `Authorization` header for their own login.
- **Apps that call each other** need the key too. But the check is at the entrance of the cluster, so code that runs inside can get around it.
- **Existing cluster:** run `unitune configure` again. From then on, each app from before refuses all requests until you
  deploy it again or run `unitune deployment key my-app --new`.
- **Anyone with admin access** to the cluster can read the keys.
- **The check** runs in the cluster, as the image `ghcr.io/cool-fire/app-guard` from the folder [`app-guard`](app-guard). It must be public.
  If the check does not run, all requests are refused.

### Your own domain, with HTTPS

Give all apps addresses such as `https://my-app.apps.example.com`. You need a domain and access to its DNS records.
Choose a part of it that nothing else uses, such as `apps.example.com`, and run the same command after each step:

```bash
unitune domain set apps.example.com
```

1. It requests a free certificate from AWS, and prints a DNS record that proves that the domain is yours. Add it at your DNS provider.
2. Once AWS has seen that record, it creates a load balancer that only answers over HTTPS, and prints the second record. Add it too.
3. Once that record works, it moves all apps to their new addresses and removes the old load balancer.

AWS can need half an hour to see the first record, sometimes longer. Until step 3, the old addresses keep working. During it, apps do not answer for a few seconds.

Both records are of the type `CNAME`. At OVHcloud, open Web Cloud > Domains & DNS > your domain > DNS zone > Create a record:

| | Subdomain | Target |
|---|---|---|
| Printed | `_a1b2.apps.example.com` | `_c3d4.acm-validations.aws.` |
| What you enter for the domain `example.com` | `_a1b2.apps` | the same |
| The second record | `*.apps` | `....elb.us-east-1.amazonaws.com.` |

Before you click Add, check the preview: your domain must appear once in the name, and the target must end with one dot.
Another provider may want the full name, or a target without the dot.

- **After step 3** the old addresses and plain HTTP no longer work, so change the programs that use them soon: AWS can give the old address to someone else, who would then get their keys.
  Keys that were used before may have been read: replace them with `unitune deployment key my-app --new`.
- **Cost:** the certificate is free, and the new load balancer costs as much as the old one. Until step 3 you pay for both, about $0.05 an hour extra in `us-east-1`.
- **Keep both records.** AWS renews the certificate by itself, and needs the first record for that.
- **Another domain:** run the command with the new name. The domain before keeps working until step 3, which then removes it. To stop halfway, run the command with the domain that is in use, which removes the other load balancer.
- **After `unitune destroy`** the certificate stays. On a new cluster in the same region, run the command again: it only needs the second record, with a new target.
- **If AWS refuses the certificate,** the command says why. With `CAA_ERROR`, a CAA record of your domain only allows other companies: add one with the tag `issuewild` and the value `amazon.com`.
- **If one app does not answer** at its new address, look for an own DNS record with its name, such as `my-app.apps`. It wins over the second record, so delete it.
- **Permissions:** only this command needs `acm:ListCertificates`, `acm:DescribeCertificate` and `acm:RequestCertificate`.
- **Apps see plain HTTP,** as HTTPS ends at the load balancer. An app that builds links or redirects to itself must be told its `https://` address, or use relative ones.
- **The domain** can have at most 62 characters. An existing cluster needs `unitune configure` first.

### Secrets

A secret holds values such as access tokens. Create it once, then name it when you deploy:

```bash
unitune secret create hugging-face HUGGING_FACE_HUB_TOKEN # asks for the value, hidden
unitune deploy --secret hugging-face

unitune secret list                # names and keys, never values
unitune secret delete hugging-face # refused while an app or a running build uses it
```

The running app gets every key as an environment variable. The build gets every key as a build secret.
This `Dockerfile` line downloads a private model during the build:

```dockerfile
RUN --mount=type=secret,id=HUGGING_FACE_HUB_TOKEN \
    HF_TOKEN=$(cat /run/secrets/HUGGING_FACE_HUB_TOKEN) hf download me/my-model --local-dir /models
```

- The value is not in the image, unless your `Dockerfile` writes it to a file.
- With only `KEY`, the value comes from the environment variable of that name, else you are asked for it. `KEY=value` also works, but leaves the value in your shell history.
- Creating a secret again replaces it with all its keys. Running copies keep the old value until they restart, and a new deploy uses the new one.
- Anyone with admin access to the cluster can read the secrets.

### Manage your apps

```bash
unitune deployment list                # every app, what it is doing and its URL
unitune deployment describe my-app     # status, settings, and what is wrong
unitune deployment logs my-app         # the last 100 lines of each copy, -f keeps following
unitune deployment key my-app          # the key that requests need, --new replaces it
unitune deployment delete my-app       # the app, its key and its images, --yes skips the question
```

```
NAME      STATUS                  COPIES  GPU   URL
my-model  Running, update failed  1       1 T4  http://my-model.unitune-apps.1.2.3.4.sslip.io
my-site   Idle                    0       -     http://my-site.unitune-apps.1.2.3.4.sslip.io
```

| Status | Meaning |
|---|---|
| `Running` | It works and has at least one copy |
| `Idle` | It works, but has no copy because nobody uses it |
| `Starting`, `Updating` | A copy or a new version is not ready yet. While `Updating`, the version before still serves |
| `Failed` | No version works |
| `Crashing` | It worked, but its copies keep stopping |
| `..., update failed` | The newest version does not work, so the one before keeps serving |

- **Copies** that start or crash count too, as they cost money. Copies that are stopping do not count.
- **Logs disappear with their copy.** An idle app has none, and unitune stores none. `logs` does not start the app: send it a request first.
- **Several copies:** each log line starts with its copy, such as `[00002-x7k9q]`: version 2, and a random name.
- **`logs -f`** goes on by itself after a lost connection or a restart of the app. If an app restarts twice within seconds, lines in between can be missing.
- **`delete` cannot be undone.** It also deletes the app's key, and its images, except those that another app uses or that unitune did not build.
  That needs the AWS permission `ecr:BatchDeleteImage`. If it fails, `delete` prints the images that are left, as no later command finds them.
- **Secrets stay.** Delete them with `unitune secret delete`.
- **An app that is being deployed** while you delete it comes back once its build is done.

### Good to know

- Apps are only reachable over plain HTTP until you set up [your own domain](#your-own-domain-with-https). Anyone with the URL can use an app that is deployed with `--public`.
- An idle app stops. The next request waits while it starts, which can take a minute or two if it needs a new machine. `--min-scale 1` avoids that, but keeps a machine running.
- A request can take at most 5 minutes.
- If a new version fails to start, the previous one keeps serving.
- After a successful deploy, the app's old images are deleted, except the one that served before. That needs the AWS permission
  `ecr:BatchDeleteImage`; without it, the deploy only prints a warning.
- Files an app saves are lost when its copy stops.
- Without your own domain, the URLs rely on [sslip.io](https://sslip.io), a public DNS service.
- The load balancer that all apps share costs money even without apps.

## GPU machines

`unitune configure` also prepares the cluster for GPU machines: AWS `g4dn` (T4), `g5` (A10G), `g6` (L4) and `g6e` (L40S).
None runs, and none costs anything, until an app asks for a GPU. An empty one is removed after about a minute.

To serve a model, put it in the image, for example with `COPY my-model /models` in the `Dockerfile`, and ask for a GPU:

```bash
unitune deploy --gpus 1 --gpu-type T4 --cpu 3000 --memory 12000
```

`--cpu` and `--memory` keep their small defaults, which are too little for most models.
If the app runs out of memory, `unitune deploy` says so.

| | T4 | L4 | A10G | L40S |
|---|---|---|---|---|
| Cost per hour while the smallest machine runs, in `us-east-1` | from $0.53 | from $0.80 | from $1.01 | from $1.86 |

- **Existing cluster:** run `unitune configure` again.
- **AWS limit:** new AWS accounts often may not start any GPU machine. In the AWS console, open Service Quotas > Amazon EC2 and
  request more of "Running On-Demand G and VT instances". It counts vCPUs: 1 GPU needs 4, 2 to 4 need 48, and 5 to 8 need 96 (T4) or 192.
  `unitune deploy` checks this first, if you have the permission `servicequotas:GetServiceQuota`.
- **2 or 3 GPUs cost the same as 4,** and 5 to 7 the same as 8, as no machine has these numbers.
- **Idle apps:** a GPU app stops after 15 minutes without requests, other apps after about 1.5. `--min-scale 1` on a T4 costs about $380 a month.
- **First request after that:** it can fail, as a request takes at most 5 minutes and a new machine or a large model can take longer. Try again once the app is up.
- **Updates** need a second GPU, and room in the AWS limit, while the old version still serves.
- **A version that does not start** can keep its machine running for up to about 30 minutes. Stopping `unitune deploy` does not end it sooner.
- **Large models:** up to about 15 GB is what this is made for. Every deploy uploads the model again: 15 GB at 50 Mbit/s take about 40 minutes.
  Raise `--timeout` if the build takes longer than an hour.
- **Image storage** costs about $0.10 per GB a month, so up to $5 for the two images of 25 GB that are kept.

### Nydus

An app with a GPU starts before its whole image is downloaded: [Nydus](https://nydus.dev) fetches the parts that the app reads first,
and the rest in the background. This needs no change to your `Dockerfile`.

It is not faster for every app. One that reads its whole model before it answers still waits for all of it.
To compare, or if Nydus causes trouble, turn it off in the config file and deploy again:

```yaml
nydus: false
```

- **Existing cluster:** run `unitune configure` again.
- **Building** uses the image `ghcr.io/cool-fire/buildkit-nydus`, made from the folder [`buildkit-nydus`](buildkit-nydus). It must be public.
  In a fork, change the name in `templates/buildkit_job.yaml` and `testdata/nydus_job.yaml` in `unitune-cli/pkg/k8s`, run the workflow "Publish images",
  then set the package to public once: on GitHub, open the package > Package settings > Change visibility.
- **A machine that cannot install Nydus** turns itself off and is replaced, so it runs no app at all, also none with `nydus: false`.
- **While the app runs,** the machine renews its login to the registry by itself.

#### How a GPU app gets its machine and Nydus

The NodePool creates its machines with the EC2NodeClass, so each one gets both the label and the `userData`, its start script and settings.

```mermaid
%%{init: {"flowchart": {"wrappingWidth": 400}}}%%
flowchart TB
  subgraph setup["From unitune configure"]
    direction TB
    NP["<b>NodePool gpu</b><br>gives its machines the label<br>unitune/nydus: 'true'"]
    RC["<b>RuntimeClass nydus</b><br>nodeSelector: unitune/nydus: 'true'<br>handler: nydus"]
    NC["<b>EC2NodeClass gpu</b><br>userData: installs Nydus and adds<br>the runtime nydus to containerd"]
    NP <-. "label = nodeSelector" .-> RC
    RC <-. "handler = runtime name" .-> NC
  end
  CLI["<b>1. unitune deploy</b> writes in the app<br>runtimeClassName: nydus"]
  subgraph cluster["In the cluster"]
    direction TB
    K8S["<b>2. Kubernetes</b> copies the nodeSelector<br>of this RuntimeClass into the app's pod"]
    KAR["<b>3. Karpenter</b> starts a machine from the<br>NodePool, if no running one fits"]
    K8S --> KAR
  end
  subgraph machine["On the GPU machine"]
    direction TB
    UD["On a new machine, <b>userData</b> runs once,<br>before the machine joins the cluster"]
    KUB["<b>4. The kubelet</b> reads the handler and<br>tells containerd: use the runtime nydus"]
    CON["<b>5. containerd</b> lets Nydus provide the files.<br>The app starts without waiting for all of them"]
    UD --> KUB --> CON
  end
  setup --> CLI --> cluster --> machine
```

The machine must also have the app's `--gpu-type`. With `nydus: false`, the app has no `runtimeClassName`,
so containerd uses its normal runtime and downloads the whole image first.
For now, `unitune deploy` also gives containerd the name `nydus` in an annotation, as the kubelet does not pass it on when it downloads an image.

### Look around on a GPU machine

To look around on a running GPU machine, find its id and open a shell. This needs the AWS CLI with its
[Session Manager plugin](https://docs.aws.amazon.com/systems-manager/latest/userguide/session-manager-working-with-install-plugin.html).

```bash
aws ec2 describe-instances --query 'Reservations[].Instances[].InstanceId' --output text \
  --filters Name=tag:karpenter.sh/nodepool,Values=gpu Name=instance-state-name,Values=running
aws ssm start-session --target <instance-id>

# then, in that shell
nvidia-smi                    # the GPU, its driver and what uses it
sudo journalctl -u kubelet -e # why a pod does not start
df -h                         # free disk space

# Nydus
systemctl status nydus-snapshotter        # is it running, and one nydusd per image
sudo journalctl -u nydus-snapshotter -e   # why an image cannot be read
sudo du -sh /var/lib/containerd/io.containerd.snapshotter.v1.nydus/cache # how much is downloaded
sudo less /var/log/cloud-init-output.log  # its installation, when the machine started
```
