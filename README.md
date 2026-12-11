# argocd-render

CLI-утилита для рендеринга Helm-чартов и генерации ArgoCD Application CR. Написана на Go, шаблоны встроены в бинарник.

## Возможности

- Трассируемость: все сгенерированные CR (Application, AppProject) несут лейбл `argocd-render-version` — версию тулзы, которой манифест сгенерирован (фильтр: `kubectl get applications -A -l argocd-render-version=v0.9.9`)
- Два режима работы: генерация Application CR (default) и полный рендер в raw YAML (full-render)
- Гибридные приложения: helm-чарт + raw-манифесты (`manifests/`) в одном приложении
- Инфраструктура: namespaces, RBAC, ServiceAccounts, NetworkPolicy, Kyverno-политики (чарт kubernetes-resources)
- Orphaned resources мониторинг в AppProject (main.yaml → `orphanedResources`)
- Интеграция с SOPS (age) для шифрования секретов
- Параллельный рендеринг приложений
- Кэширование зависимостей Helm (MD5)
- Встроенные шаблоны Application CR — не нужны внешние файлы
- Поддержка `--set key=value` для переопределения values в CI/CD пайплайнах
- Кросс-компиляция под linux amd64/arm64 и darwin arm64

## Режимы работы

### Default mode

Генерирует только ArgoCD Application CR. ArgoCD сам рендерит Helm-чарты при синхронизации.

Для приложений с SOPS-секретами генерируется Application с `plugin: {name: sops}` — рендеринг происходит через CMP sidecar в repo-server.

```
argocd-render --stage production
```

Результат: `rendered/argocd/applications/<stage>-<app>.yaml`

### Full-render mode

Рендерит Helm-чарты в статический YAML через `helm template`, затем генерирует Application CR с directory source на отрендеренные файлы. Секреты автоматически перешифровываются через SOPS.

```
argocd-render --full-render --stage production
```

Результат:
- `rendered/<stage>/apps/<app>/<kind>/<name>.yaml` — отрендеренные манифесты
- `rendered/argocd/applications/<stage>-<app>.yaml` — Application CR

## Установка

### Сборка из исходников

Требуется Go 1.24+:

```bash
make build
# бинарник: build/argocd-render
```

### Кросс-компиляция

```bash
make build-linux-amd64     # Linux x86_64
make build-linux-arm64     # Linux ARM64 (Mac M-series, AWS Graviton)
make build-darwin-arm64    # macOS Apple Silicon
make build-all             # все платформы сразу
```

Бинарники кладутся в `build/`:
```
build/
├── argocd-render-linux-amd64
├── argocd-render-linux-arm64
└── argocd-render-darwin-arm64
```

### Docker-образ

Образ включает бинарник + helm v3.19.2 + sops v3.12.2. Подходит для CI/CD пайплайнов.

```bash
# Сборка
make image TAG=v0.1.0

# Пуш в registry
make push TAG=v0.1.0

# ARM64
make image-arm64 TAG=v0.1.0
make push-arm64  TAG=v0.1.0

# Оба архитектуры
make image-all push-all TAG=v0.1.0
```

Переменные `IMAGE` и `TAG` можно задать через окружение:
```bash
export IMAGE=registry.example.com/tools/argocd-render
export TAG=v1.2.3
make image push
```

## Использование

### Базовые команды

```bash
# Рендер всех stage
argocd-render

# Рендер конкретного stage
argocd-render --stage production

# Рендер конкретного приложения
argocd-render --stage production --app grafana
# остальные приложения stage не рендерятся, но их Application и rendered-каталоги
# сохраняются; чистятся только приложения, удалённые из каталога stage

# Полный рендер (raw YAML)
argocd-render --full-render
argocd-render --full-render --stage production

# Отладка (включает --debug в helm)
argocd-render --debug --stage production
```

### Переопределение values (--set)

Для CI/CD пайплайнов — переопределение values поверх values.yaml:

```bash
# Скалярные значения
argocd-render --set image.tag=v1.2.3

# Вложенные ключи (точка как разделитель)
argocd-render --set image.repository=registry.example.com/app

# Несколько значений
argocd-render --set image.tag=v1.2.3 --set replicas=3 --set resources.enabled=true

# Числа и булевы значения распознаются автоматически
argocd-render --set replicas=5 --set service.enabled=false
```

Можно указать несколько `--set` — значения мержатся поверх values.yaml и secrets.yaml.

### Инициализация репозитория

```bash
# Создать базовую структуру + example stage
argocd-render --init

# Создать структуру + example stage + указанный stage
argocd-render --init production

# Создать только projects/root-project.yaml (конфиг argocd)
argocd-render --init-config
```

`--init` создаёт:
```
charts/
projects/
.gitignore
projects/example/
├── apps/
├── namespaces/
├── rbac/
├── networkpolicy/
└── main.yaml
```

`--init-config` создаёт `projects/root-project.yaml` с примером конфигурации argocd. Нужен только в gitops-репозиториях (где stage использует `projectNamespace`), в репозиториях приложений — не требуется.

### SOPS шифрование/дешифрование

`--encrypt`/`--decrypt` обрабатывают **только файлы секретов** — те, чьё имя начинается на `secrets` (`secrets.yaml`, `secrets.yml`, `secrets-db.yaml` и т.п.). Остальные YAML (`app.yaml`, `values.yaml`, `.sops.yaml`) не трогаются — они читаются рендером как открытые метаданные. Это позволяет безопасно запускать шифрование на всей папке приложения.

```bash
# Зашифровать все secrets* в папке приложения (несколько файлов сразу)
argocd-render --encrypt projects/production/apps/myapp/

# Зашифровать один файл
argocd-render --encrypt projects/production/apps/myapp/secrets.yaml

# Расшифровать все secrets* в папке приложения
argocd-render --decrypt projects/production/apps/myapp/

# Расшифровать один файл
argocd-render --decrypt projects/production/apps/myapp/secrets.yaml
```

Файлы определяются как SOPS-зашифрованные по наличию поля `sops:` в YAML. Правила шифрования (age-ключ) берутся из `.sops.yaml` в корне репозитория.

### CMP sidecar и приватные репозитории

Директория `tools/` содержит образ CMP sidecar для `argocd-repo-server` и утилиты для рендера приложений с SOPS-секретами прямо в кластере:

```
tools/
├── cmp-sops/                # образ CMP sidecar
│   ├── Dockerfile           # argocd + sops + helm + helm-secrets + helm-repo-sync
│   ├── sops-generate.sh     # CMP-генератор: helm secrets template / sops -d
│   └── helm-repo-sync/      # Go CLI: ArgoCD repository-Secret'ы → helm repositories.yaml
└── sops/                    # утилиты локального шифрования
    ├── Makefile             # make encrypt/decrypt (sops)
    └── .sops.example.yaml   # пример .sops.yaml
```

#### Версия и обновление CMP sidecar

Скрипт генератора и его фичи (например, аппенд `manifests/` в гибридных приложениях — с v0.5.0) **запекаются в образ** при сборке: релизы тулзы sidecar не обновляют. Версия видна по флагу и в логах каждого рендера:

```bash
# сборка с версией из git
docker build tools/cmp-sops/ --build-arg CMP_SOPS_VERSION=$(git describe --tags --always) -t argocd-sops-cmp:<ver>

# какая версия деплоена в кластере
kubectl exec -n <argocd-ns> <repo-server-pod> -c <cmp-sidecar> -- sops-generate.sh --version
# либо баннер [sops-cmp] cmp-sops <ver> в логах repo-server при рендере
```

Обновление: пересобрать образ → запушить в registry → обновить тег образа sidecar'а в helm-values ArgoCD → рестарт repo-server. Симптом устаревшего образа: «фича работает локально, но не в кластере» — сверяйте версию первым делом.

#### Приватные helm-зависимости в CMP sidecar

ArgoCD v3 не прокидывает repository-credentials в CMP sidecar (нативно — только Git через `provideGitCreds`). Поэтому `helm dep build` в плагине падает на приватных helm-репозиториях. `tools/cmp-sops/helm-repo-sync` закрывает этот провал: читает Secret'ы с label `argocd.argoproj.io/secret-type=repository` (`type: helm`) через in-cluster Kubernetes API и пишет helm-совместимый `repositories.yaml`.

**Сборка образа:**
```bash
docker build tools/cmp-sops/ -t argocd-sops-cmp:latest
```
(контекст сборки — `tools/cmp-sops/`, Dockerfile там же)

**Подключение:**
1. Дать repo-server права (для helm-repo-sync) — через блок `repoServer.rbac` в ArgoCD helm-values:
   ```yaml
   repoServer:
     rbac:
       - apiGroups: [""]
         resources: ["secrets"]
         verbs: ["get", "list"]
       - apiGroups: ["argoproj.io"]
         resources: ["appprojects"]
         verbs: ["get"]
   ```
   `secrets` — для чтения repository-Secret'ов (только с label `argocd.argoproj.io/secret-type=repository`). `appprojects` — для чтения `spec.sourceRepos`, по которому helm-repo-sync фильтрует credentials и валидирует Chart.yaml dependencies (см. ниже «Security»). Чарт создаст Role и привяжет её к ServiceAccount repo-server'а.
2. Настроить CMP sidecar на использование образа (ConfigManagementPlugin manifest — в репозитории ArgoCD-инсталляции).

**Переменные helm-repo-sync** (env в контейнере sidecar):

| Переменная | По умолчанию | Описание |
|-----------|--------------|----------|
| `CMP_HELM_REPO_SYNC_TTL` | `86400` | Секунды жизни кэша `repositories.yaml`. В течение TTL повторные запуски пропускаются |
| `CMP_HELM_REPO_SYNC_OUT` | `/tmp/helm-config/repositories-<project>.yaml` | Путь к выходному файлу (по умолчанию per-project; override для debug) |
| `CMP_HELM_REPO_SYNC_NAMESPACE` | из serviceaccount | Namespace для чтения Secret'ов |
| `CMP_HELM_REPO_SYNC_INSECURE` | `0` | `1`/`true` — отключить проверку TLS (debug) |

Credentials не покидают pod (`emptyDir`, uid 999, файл `0600`) и не логируются. Покрытие: HTTP/HTTPS helm-репо. OCI-registry и Git-сабчарты не покрываются (последние — через нативный `provideGitCreds`).

Подробнее — в `tools/cmp-sops/helm-repo-sync/README.md`.

### Очистка удалённых stage

При **любом** рендере (default, full-render, с `--stage` или без) удаляются артефакты stage'ей, которых больше нет в `projects/`: Application YAML (включая `<stage>-<repo>-bootstrap`), файл `rendered/argocd/projects/<stage>.yaml` и каталог `rendered/<stage>/`. Keep-set берётся из самого репозитория — удаляются только настоящие сироты, живые stage'и не затрагиваются. После коммита удалений ArgoCD убирает соответствующие Application из кластера (каскад зависит от prune-настроек вашего app-of-apps).

### Очистка кэша и артефактов

```bash
argocd-render --clean
```

Удаляет артефакты `helm dep` и кэш рендера, чтобы следующий рендер пересобрал всё с нуля. Удаляет по каждому чарту:
- `charts/<chart>/charts/*.tgz` — vendored dependencies
- `charts/<chart>/Chart.lock` — helm dependency lockfile
- `charts/<chart>/.dep.md5` — кэш-маркер argocd-render (хеш для skip-логики `helm dep build`)

И глобальный кэш `.render-cache/` (helm cache/config/data).

`--clean` — автономная команда: выполняет очистку и завершается, рендер не запускается. Удобно, когда `helm dep build` тащит устаревшие зависимости или кэш повредился.

### Цветной вывод

В терминале вывод подсвечивается: зелёный — успех (Rendered/Application/Created/Done), красный — ошибки, жёлтый — предупреждения и пропуски. Для пайпов, редиректов и CI вывод остаётся чистым текстом; принудительно отключить — `NO_COLOR=1` (или `TERM=dumb`).

### Версия

```bash
argocd-render --version
# argocd-render v0.1.0

argocd-render --help
# argocd-render v0.1.0 — GitOps Render Tool
```

## Структура репозитория

```
.
├── projects/
│   ├── root-project.yaml                    # глобальный конфиг argocd (gitops-репо)
│   └── <stage>/
│       ├── main.yaml                        # конфиг stage
│       ├── apps/
│       │   └── <app>/
│       │       ├── app.yaml                 # chartName (helm-часть) и/или manifests/
│       │       ├── values.yaml
│       │       ├── secrets.yaml             # SOPS values (helm-часть)
│       │       └── manifests/               # raw-манифесты (yaml как есть)
│       ├── namespaces/
│       ├── rbac/
│       ├── networkpolicy/
│       ├── kyvernopolicy/                  # Kyverno-политики (values для чарта)
│       ├── imagepullsecret/                # pull-секреты регистри в ns проекта
│       │   ├── app.yaml                    # chartName: kubernetes-resources
│       │   ├── values.yaml                 # secretName, namespaces (ALL/список)
│       │   └── secrets.yaml                # креды (SOPS)
│       └── servicemesh/                    # Istio/mesh-ресурсы: values чарта из app.yaml chartName
│           ├── app.yaml                    # chartName: istio-resources (+ syncPolicy-кастомизация)
│           ├── <svc>.yaml
│           └── manifests/                  # raw YAML одним пакетом (в т.ч. SOPS)
├── charts/
│   ├── universal-helm-chart/                # Helm-чарт приложения
│   │   ├── Chart.yaml
│   │   ├── values.yaml
│   │   └── charts/
│   │       └── base-0.0.52.tgz
│   ├── kubernetes-resources/                # инфраструктурный чарт
│   │   ├── Chart.yaml
│   │   ├── values.yaml
│   │   └── templates/
│   │       ├── namespace.yaml
│   │       ├── rbac.yaml
│   │       ├── serviceaccount.yaml
│   │       ├── networkpolicy.yaml
│   │       ├── kyverno.yaml
│   │       ├── imagepullsecret.yaml
│   │       └── project.yaml
│   └── my-app/                              # кастомный чарт
│       ├── Chart.yaml
│       └── ...
└── rendered/                                # выходные данные (генерируется)
    ├── <stage>/apps/<app>/<kind>/           # raw YAML (full-render mode)
    └── argocd/applications/                 # Application CR (оба режима)
```

## Конфигурация

### projects/root-project.yaml (глобальный конфиг argocd)

Конфигурация ArgoCD для gitops-репозитория. Создаётся через `argocd-render --init-config`.

```yaml
argocd:
  root-namespace: argocd-system       # namespace для AppProject
  root-project: default               # ArgoCD project для bootstrap-приложений
  root-repo-url: https://git.example.com/org/gitops.git  # URL корневого репо
```

Файл требуется только если stage использует `projectNamespace` (т.е. это gitops-репозиторий). В репозиториях приложений `root-project.yaml` не нужен — параметры берутся из `main.yaml` stage.

Валидация: при наличии `projectNamespace` в stage проверяются обязательные поля `argocd.root-project` и `argocd.root-repo-url`. При отсутствии или неполном конфиге рендер падает с понятной ошибкой и примером.

### main.yaml (stage)

```yaml
repoUrl: https://git.example.com/org/apps.git    # URL репозитория
branch: master                                    # ветка
server: https://kubernetes.default.svc            # API server (опционально)
description: Production environment               # описание (опционально)
project: production                               # ArgoCD project по умолчанию (опционально)
projectNamespace: int-rvc                         # namespace для stage проекта (опционально)
sourceRepos:                                      # внешние репозитории (опционально)
  - url: https://git.example.com/org/infra.git
    branch: main
    path: rendered/argocd/applications
    namespace: argocd-apps                        # опционально: ns bootstrap'а этого репо
    # path = путь до Applications в ЧУЖОМ репо (дефолт rendered/argocd/applications).
    # namespace = где создавать bootstrap и его child-Applications на целевом
    #   кластере (дефолт root-namespace); для чужих репо — выделенный ns (не
    #   argocd-system), объявленный в namespaces/.
    # Каждая запись → Application "<stage>-<repo>-bootstrap" (syncWave 5, prune false).
    # Имя всегда содержит digest записи (url|branch|path|namespace) — один вход
    # или несколько: детерминированно, стабильно при перестановке списка,
    # добавление записей не переименовывает существующие. Точный дубль — ошибка.
    # Приложения чужих репо: app.yaml -> namespace, app values -> values.yaml и т.д.
projectSourceRepos:                               # helm-репо URLs → AppProject sourceRepos (опционально)
  - https://helm.example.com/charts
  - https://charts.helm.sh/stable
orphanedResources:                                # мониторинг orphaned-ресурсов (опционально)
  warn: true
  ignore:
    - kind: Secret
      name: "*.example.com"
clusterName: home-190                             # деплой по имени кластера (опционально)
extraDestinations:                                # расширение allowlist проекта (опционально)
  - namespace: kube-system                        # без server/name наследует режим stage
  - namespace: monitoring
    server: https://other-cluster.example.com     # или явный URL
```

`projectNamespace` — destination.namespace repo-bootstrap-приложений: где на **целевом кластере** создаются child-Applications из внешнего репо. Дефолт — root-namespace; имя stage не используется (такой ns обычно не существует на целевом кластере). Сам CR bootstrap'а при этом живёт в **домашнем** кластере — `metadata.namespace` = root-namespace всегда (ArgoCD должен уметь создать CR у себя). Если `projectNamespace` задан, рендер требует наличия `projects/root-project.yaml`; если не задан и root-project.yaml нет — конфиг argocd не требуется.

`extraDestinations` — дополнительные destination AppProject **без** генерации namespace-Application: деплой в неймспейсы, которые stage не владеет (kube-system, чужие ns). Дописываются после автосгенерированных destinations (dedupe); entry без `server`/`name` наследует режим stage (`clusterName` → name-based, иначе `server`); entry без `namespace` — ошибка рендера.

`clusterName` — имя кластера, как он зарегистрирован в ArgoCD (`argocd cluster list`). При заданном `clusterName` **все** destination переключаются на name-based: Application'ы (приложения, инфра, bootstrap) и AppProject destinations получают `{name: <clusterName>, namespace}` вместо `{server, namespace}` (ArgoCD запрещает оба поля сразу). Приоритет: `clusterName` задан → name-based везде, `server` игнорируется; `clusterName` не задан → server-based как раньше (дефолт `https://kubernetes.default.svc`). Name-based AppProject destinations требуют ArgoCD ≥ 2.4.

`projectSourceRepos` — список helm-репозиториев (plain URL-строки), попадающих в AppProject `spec.sourceRepos`. Необходим для Applications на native `source.helm`, зависящих от helm-репозиториев: без записи в `sourceRepos` ArgoCD откажет в доступе к репо. К `repoUrl` stage добавляются все URLs из списка (с дедупликацией). Не путать с `sourceRepos` — последний задаёт git-репозитории (`{url, branch, path}`) для bootstrap-Applications и в AppProject не попадает.

`orphanedResources` — попадает в `spec.orphanedResources` AppProject ([orphaned resources monitoring](https://argo-cd.readthedocs.io/en/stable/user-guide/orphaned-resources/)): `warn` — предупреждать о ресурсах в namespaces проекта, не принадлежащих ни одному Application; `ignore` — исключения (`group`/`kind`/`name`, `name` поддерживает glob). Orphaned-ресурсы видны в UI ArgoCD и удаляются из него вручную — рендер их не трогает. ⚠️ Мониторинг нагружает ArgoCD: не включайте `warn` для проектов с высоконагруженными namespaces (kube-system и т.п.); можно начать с `warn: false` (ресурсы видны в UI без предупреждений).

### app.yaml (приложение)

```yaml
chartName: universal-helm-chart       # имя чарта в charts/
namespace: production                 # целевой namespace
project: production                   # ArgoCD project (опционально, по умолчанию из main.yaml)
syncWave: "10"                        # sync wave (опционально, по умолчанию "10")
ignoreDifferences:                    # ignoreDifferences для Application (опционально)
  - group: apps
    kind: Deployment
    jsonPointers:
      - /spec/replicas
encryptKinds:                         # типы ресурсов для SOPS-шифрования
  - secret
```

#### Примеры app.yaml

Обычное приложение:
```yaml
chartName: universal-helm-chart
namespace: production
```

Несколько values-файлов (переопределения поверх базы):
```
projects/home-190/apps/argocd/
├── app.yaml
├── values.yaml          # база
├── values-2.yaml        # переопределяет часть значений базы
└── values-3.yaml        # переопределяет поверх values-2
```
Файлы `values-<имя>.yaml/.yml` мержатся поверх `values.yaml` **в алфавитном порядке имён**, затем `secrets.yaml` (SOPS), затем `--set`. Итоговый приоритет: `chart values.yaml` → `values.yaml` → `values-*.yaml` (a→z) → `secrets.yaml` → `--set`. Работает в обоих режимах (в default-режиме файлы дописываются в `source.helm.valueFiles`). `values-*` не шифруются — для секретов остаётся `secrets*` + `--encrypt`.

**Chart-слой**: чарт может нести свои дефолты и секреты — `charts/<chart>/values-*.yaml` и `charts/<chart>/secrets*.yaml`. Они применяются ко всем приложениям этого чарта автоматически (слой между дефолтами чарта и app-values), во всех режимах. SOPS-шифрованные chart-secrets поддержаны во всех режимах: приложение чарта с `secrets*` **автоматически становится plugin-приложением** (default → `plugin: {name: sops}`; full-render → отрендеренные Secret-манифесты перешифровываются в git). Требуется sidecar ≥ v0.9.6.

В plugin-режиме (приложения с `secrets.yaml` → CMP sidecar) порядок тот же: CMP собирает `-f` цепочку `values.yaml → values-* (a→z) → secrets*` сам. Сортировка байтовая в обоих режимах (`values-10.yaml` раньше `values-2.yaml`) — при 10+ файлах нумеруйте `values-01`, `values-02`. В multi-env режиме (`VALUES_ENV`) файлы `values-*` env-скоупеды: берётся только `values-$ENV.yaml`.

Приложение с SOPS-секретами:
```yaml
chartName: universal-helm-chart
namespace: production
encryptKinds:
  - secret
```

Namespace (через kubernetes-resources):
```yaml
chartName: kubernetes-resources
namespace: production
syncWave: "0"
```

RBAC доступы:
```yaml
chartName: kubernetes-resources
namespace: default
syncWave: "1"
```

AppProject:
```yaml
chartName: kubernetes-resources
namespace: argocd-system
project: default
syncWave: "-10"
```

#### Гибридный режим: raw-манифесты (manifests/)

Приложение может состоять из helm-части, raw-части или обеих сразу. Состав определяется структурой, без флагов:

- `chartName` в app.yaml → helm-часть (чарт из `charts/`, values, secrets values);
- папка `manifests/` в каталоге приложения → raw-часть (обычные YAML-манифесты, как `kubectl apply -f`);
- обе → комбинированное приложение.

```
projects/production/apps/external-service/
├── app.yaml          # namespace, syncWave, encryptKinds — общие для обеих частей
├── manifests/        # raw-манифесты
│   ├── crd.yaml
│   └── secrets.yaml  # SOPS-зашифрованный Secret (см. ниже)
```

Только raw (chartName не указывается):
```yaml
# app.yaml
namespace: production
```

Helm + raw вместе:
```yaml
# app.yaml
chartName: universal-helm-chart
namespace: production
```

Как рендерится каждая часть:

| Режим | Default mode | Full-render |
|-------|--------------|-------------|
| только helm | Application с `source.helm` | `helm template` → `rendered/<stage>/apps/<app>/` (directory source) |
| только raw | Application с directory source на `projects/.../manifests` | манифесты копируются в `rendered/<stage>/apps/<app>/<kind>/` (directory source) |
| helm + raw | multi-source Application (`sources`: helm + directory) | обе части льются в один выходной каталог, один directory-source Application |

Правила и ограничения:

- **Коллизии запрещены**: если helm-рендер и raw-манифест определяют один объект (одинаковые kind + name) — ошибка рендера. Один объект должен иметь один источник истины.
- Namespaces указываются в самих манифестах; `namespace` из app.yaml используется как `destination.namespace` Application (fallback для ресурсов без явного namespace).
- `--set` и `values.yaml` действуют только на helm-часть; raw-манифесты не шаблонизируются.
- `syncWave`, `ignoreDifferences`, `application` (кастомизация syncPolicy) из app.yaml применяются к Application целиком, независимо от состава.

**SOPS в raw-манифестах.** Secret-манифест в `manifests/` можно хранить SOPS-зашифрованным (поле `sops:` в YAML):

- full-render: зашифрованные доки дешифруются, раскладываются по `<kind>/`, затем перешифровываются ( тот же цикл, что и для helm-секретов; `encryptKinds` из app.yaml, по умолчанию `secret`);
- default mode: для raw-приложения с секретами генерируется Application с `plugin: {name: sops}` на `projects/.../manifests` — CMP-sidecar дешифрует на лету;
- шифрование: `argocd-render --encrypt projects/production/apps/myapp/manifests/` (шифрует `secrets*` в указанной папке).

#### Кастомизация Application CR

Секция `application` в app.yaml позволяет управлять параметрами генерируемого Application CR. Все параметры опциональны — если не указаны, используются дефолты.

```yaml
chartName: universal-helm-chart
namespace: production
application:
  prune: false                                  # по умолчанию зависит от типа ресурса (см. ниже)
  selfHeal: true                                # по умолчанию true
  syncOptions:                                  # по умолчанию [ServerSideApply=true, RespectIgnoreDifferences=true]
    - ServerSideApply=true
  finalizers:                                   # по умолчанию [resources-finalizer.argocd.argoproj.io]
    - resources-finalizer.argocd.argoproj.io
    - custom-finalizer.example.com
```

Дефолт `prune` зависит от типа ресурса:

| Тип ресурса | `prune` по умолчанию | Причина |
|-------------|---------------------|---------|
| namespace | `false` | prune удалит неймспейс со всем содержимым (PVC, Secret, Deployment) |
| приложение (`apps/`) | `true` | устаревшие ресурсы очищаются при обновлениях релиза |
| rbac | `true` | аккумулируется из всех файлов, синхронизация должна сходиться |
| networkpolicy | `true` | устаревшие политики должны удаляться |
| kyvernopolicy | `true` | устаревшие политики должны удаляться |
| imagepullsecret | `true` | ns/регистри, ушедшие из конфигурации, должны чиститься |
| servicemesh | `true` | устаревшие mesh-ресурсы должны удаляться |
| repo bootstrap | `false` | хардкод, не должен пруниться |

Остальные дефолты:

| Параметр | По умолчанию |
|----------|-------------|
| `selfHeal` | `true` |
| `syncOptions` | `["ServerSideApply=true", "RespectIgnoreDifferences=true"]` |
| `finalizers` | `["resources-finalizer.argocd.argoproj.io"]` |

Явное значение `prune` в `app.yaml` всегда перекрывает дефолт.

Примеры:

Отключить prune для критичного приложения (по умолчанию для apps это `true`):
```yaml
chartName: universal-helm-chart
namespace: production
application:
  prune: false
```

Без finalizer (ресурсы не удаляются при удалении Application):
```yaml
chartName: universal-helm-chart
namespace: production
application:
  finalizers: []
```

Кастомные syncOptions:
```yaml
chartName: universal-helm-chart
namespace: production
application:
  syncOptions:
    - ServerSideApply=true
    - CreateNamespace=true
    - RespectIgnoreDifferences=true
```

#### Кастомизация инфраструктурных Application CR

Для инфраструктурных ресурсов (namespaces, rbac, networkpolicy) также доступна кастомизация Application CR. Создай файл `app.yaml` в соответствующей директории:

```
projects/<stage>/
├── networkpolicy/
│   ├── app.yaml          ← кастомизация syncPolicy
│   ├── deny-all.yaml
│   └── deny-all-rvc1.yaml
├── kyvernopolicy/
│   ├── app.yaml          ← кастомизация syncPolicy
│   └── require-labels.yaml
├── rbac/
│   ├── app.yaml          ← кастомизация syncPolicy
│   └── ...
└── namespaces/
    ├── app.yaml          ← кастомизация syncPolicy
    └── ...
```

Формат `app.yaml` для инфры — тот же, что и для приложений:

```yaml
prune: true
selfHeal: true
syncOptions:
  - ServerSideApply=true
finalizers: []
```

Пример — включить prune для namespace (по умолчанию `false`, т.к. prune неймспейса удаляет всё внутри):
```yaml
# projects/production/namespaces/app.yaml
prune: true
```

Пример — кастомные finalizers для rbac:
```yaml
# projects/production/rbac/app.yaml
finalizers: []
syncOptions:
  - ServerSideApply=true
```

Дефолтные значения (если `app.yaml` отсутствует):

| Параметр | По умолчанию |
|----------|-------------|
| `prune` | `false` для namespaces, `true` для rbac/networkpolicy/kyvernopolicy/imagepullsecret |
| `selfHeal` | `true` |
| `syncOptions` | `["ServerSideApply=true", "RespectIgnoreDifferences=true"]` |
| `finalizers` | `["resources-finalizer.argocd.argoproj.io"]` |

### values.yaml (для kubernetes-resources)

Namespace:
```yaml
namespace:
  name: production
  labels:
    env: production
  quota:
    cpu: "8"
    memory: "16Gi"
```

RBAC (плоские секции `users`/`groups`/`clusterRoles`; вместе с kube-api доступами здесь же задаются доступы ArgoCD — см. ниже):
```yaml
clusterRoles:
  list-namespaces:
    rules:
      - apiGroups: [""]
        resources: ["namespaces"]
        verbs: ["get", "list"]

users:
  dev:
    clusterRoles:
      - cr-list-namespaces
    namespaces:
      - name: production
        roles:
          - name: view
            kind: ClusterRole

groups:
  admins:
    clusterRoles:
      - cluster-admin
```

ArgoCD RBAC — единое место для доступов kube-api и ArgoCD ([argocd-rbac-operator](https://github.com/argoproj-labs/argocd-rbac-operator)). Ключ `argocdRoles` у пользователя/группы (скаляр или список) включает генерацию CR оператора — отдельный маркер не нужен; CR создаются в namespace AppProjects (`argocd.root-namespace`), имена ролей префиксуются именем stage:

```yaml
# Библиотека ролей для ГРУПП: ArgoCDProjectRole + ArgoCDProjectRoleBinding.
# Доступ строго внутри AppProject: "*" = в пределах проекта.
# Типовые роли (viewer / developer / admin) встроены в чарт — доступны везде
# без определения; локальная секция с тем же именем переопределяет встроенную.
argocdProjectRoles:
  release-manager:                    # дополнительная роль проекта (опционально)
    description: Деплой без удаления
    rules:
      - resource: applications
        verbs: [get, list, watch, sync]
        objects: ["*"]

# Библиотека ролей для ПОЛЬЗОВАТЕЛЕЙ: ArgoCDRole + ArgoCDRoleBinding (subject kind: sso).
# Правила глобальные: objects явно с проектом ("<project>/*"); голый "*" = весь кластер.
# Глобальными быть не могут (objects содержат имя проекта) — определяются в каждом проекте.
argocdUserRoles:
  production-viewer:
    rules:
      - resource: applications
        verbs: [get, list, watch]
        objects: ["production/*"]

users:
  alice:
    argocdRoles: production-viewer   # или список; из argocdUserRoles
    clusterRoles: [...]              # kube-api — как обычно

groups:
  devs:
    argocdRoles: developer           # или список; из argocdProjectRoles;
                                     # AppProject берётся автоматически = имя stage
    clusterRoles: [...]
```

Требования и поведение: оператор установлен в кластере; root-AppProject должен разрешать деплой в root-namespace; ссылка на несуществующую роль — ошибка рендера (fail-closed); роль без субъектов не рендерится; оба режима (default/full-render) поддерживаются.

**Разделение по кластерам.** CR оператора — control-plane объекты: их читает ArgoCD (и его RBAC-оператор) в кластере, где ArgoCD живёт. При наличии `argocdRoles` категория разворачивается в **два** Application:

| Application | Содержимое | Destination |
|---|---|---|
| `<stage>-rbac` | kube-api RBAC (ClusterRole/RoleBinding/SA) | **целевой** кластер stage (`server`/`clusterName`) — там пользователи работают kubectl'ом |
| `<stage>-argocd-rbac` | CR argocd-rbac-operator | **домашний** кластер (`https://kubernetes.default.svc`, `clusterName` не применяется), namespace = `argocd.root-namespace` |

Оба syncWave 1, project = `argocd.root-project`. Для stage на домашнем кластере оба смотрят в один кластер. Пользовательский конфиг не меняется: один ключ `argocdRoles` — argocd-render сам разложит по кластерам. Ключ `argocdRBAC` в значениях категории **зарезервирован**: его присутствие в файлах `rbac/` — ошибка рендера с именем файла (гейт управляет путём шаблонов per-Application, и поднятие его руками тихо уводит CR оператора на целевой кластер / роняет kube-api RBAC). В default-режиме `<stage>-argocd-rbac` получает `helm.parameters` (`argocdRBAC.enabled=true`, `argocdStage`, `argocdNamespace`); в full-render CR оператора кладутся в `rendered/<stage>/argocd-rbac/`, kube-api — в `rendered/<stage>/rbac/`. Удаление `argocdRoles` из категории убирает `<stage>-argocd-rbac` (prune подчистит CR). Миграция со старой схемы (CR оператора ехали в целевой кластер вместе с kube-api): после перерендера `<stage>-rbac` больше не содержит CR оператора — при prune=true ArgoCD удалит их с целевого кластера сам, при prune=false — руками.

ServiceAccount (объект SA создаётся автоматически из любой записи в `serviceAccounts`; `clusterRoles`/`namespaces` генерируют bindings):
```yaml
serviceAccounts:
  ci-deployer:
    saNamespace: ci                       # где живёт SA (default: "default")
    labels:                               # опционально
      team: platform
    annotations:                          # опционально (IRSA/WIF)
      eks.amazonaws.com/role-arn: arn:aws:iam::123456789:role/ci
    imagePullSecrets:                     # опционально
      - name: regcred
    automountServiceAccountToken: false   # опционально
    clusterRoles:
      - cr-list-namespaces
    namespaces:
      - name: production
        roles:
          - name: edit
            kind: ClusterRole
```

Image pull secrets — отдельная категория каталога (`imagepullsecret/` с `app.yaml`, `values.yaml` и SOPS `secrets.yaml`); полная документация — [выше](#image-pull-secrets-imagepullsecret).

Kyverno-политики (`projects/<stage>/kyvernopolicy/*.yaml`, отдельное Application `<stage>-kyvernopolicy`, syncWave 3). Application получает аннотацию `argocd.argoproj.io/compare-options: ServerSideDiff=true,IncludeMutationWebhook=true` — Kyverno мутирует ресурсы через admission-webhook, и без server-side diff ArgoCD показывает вечный drift:
```yaml
kyvernoClusterPolicies:             # ClusterPolicy — кластерные
  require-labels:
    annotations:                     # опционально (policies.kyverno.io/*)
      policies.kyverno.io/title: Require Labels
      policies.kyverno.io/severity: medium
    labels:                          # опционально
      team: platform
    spec:
      validationFailureAction: Enforce
      background: true
      rules:
        - name: require-team-label
          match:
            any:
              - resources:
                  kinds: ["Pod"]
          validate:
            message: "Label 'team' is required"
            pattern:
              metadata:
                labels:
                  team: "?*"

kyvernoPolicies:                     # Policy — namespaced
  restrict-image-pull:
    namespace: production            # default: "default"
    spec:
      validationFailureAction: Audit
      rules:
        - name: allowed-registries
          match:
            any:
              - resources:
                  kinds: ["Pod"]
          validate:
            pattern:
              spec:
                containers:
                  - image: "registry.example.com/*"
```

Best practices (GitOps policy-as-code с ArgoCD + Kyverno):

- **Начинайте с `validationFailureAction: Audit`** и наблюдайте нарушения, затем повышайте до `Enforce` обычным коммитом. В Audit-режиме нарушения видны в PolicyReport: `kubectl get policyreport -A`, `kubectl describe clusterpolicyreport <name>`.
- Аннотации `policies.kyverno.io/*` (`title`, `category`, `severity`, `description`) попадают в PolicyReport и `kubectl describe` — заполняйте их, политики перестают быть «безликими».
- Если сам Kyverno деплоится через argocd-render — задайте ему syncWave ниже 3 (через `app.yaml`), чтобы он установился раньше своих политик.
- Готовый пример политики: `restrict-external-ips` (блокировка `Service.spec.externalIPs`, MITM-вектор CVE-2020-8554) — в `values.yaml` чарта. Секции values: `kyvernoClusterPolicies` (ClusterPolicy) и `kyvernoPolicies` (namespaced Policy).

### Image pull secrets (imagepullsecret/)

Pull-секреты docker-регистри (`projects/<stage>/imagepullsecret/`, syncWave 1 — раньше apps, приложения тянут образы сразу). Kubernetes требует, чтобы Secret жил **в том же namespace, что и Pod** — кластерного «общего» секрета нет.

Механика «средствами Argo»: чарт рендерит **один Secret без `metadata.namespace`**, а argocd-render создаёт **по Application на каждый namespace** (`<stage>-imagepullsecret-<ns>`) — ArgoCD кладёт Secret в `destination.namespace` каждого. Все Application'ы смотрят на один каталог (один общий SOPS `secrets.yaml` — без дублирования кредов); список ns задаётся селектором `namespaces`, набор Application'ов им определяется.

```yaml
# projects/<stage>/imagepullsecret/app.yaml
chartName: kubernetes-resources   # обязателен — точка входа CMP-генератора (chart фиксирован)
namespace: argocd-system          # = argocd.root-namespace (helm release ns, на деплой не влияет)
```

```yaml
# projects/<stage>/imagepullsecret/values.yaml (открытый)
imagePullSecret:
  secretName: regcred             # имя Secret (default: regcred)
  namespaces: ALL                 # ALL = все ns из namespaces/ ИЛИ явный список:
  # namespaces: [int-rvc, ext-rvc]
  linkToDefaultSA: false          # true = прописать imagePullSecrets в SA default
  registries:                     # ключи регистри; КРЕДЫ — в secrets.yaml!
    registry.example.com: {}
```

```yaml
# projects/<stage>/imagepullsecret/secrets.yaml — SOPS (argocd-render --encrypt projects/<stage>/imagepullsecret/)
imagePullSecret:
  registries:
    registry.example.com:
      username: deploy
      password: glpat-xxxx
      email: ci@example.com       # опционально
```

Валидация fail-closed на этапе рендера: явный список ns сверяется с категорией `namespaces/` (опечатка = ошибка со списком доступных ns), `ALL` при пустой категории — ошибка, отсутствие username/password у регистри — ошибка. Один Secret может нести несколько регистри (карта `auths`).

Режимы: **default** — Application'ы plugin `sops` (CMP расшифровывает `secrets.yaml` в кластере на лету, креды не попадают в rendered-репозиторий); **full-render** — per-ns каталоги `rendered/<stage>/imagepullsecret/<ns>/`, rendered Secret'ы перешифровываются SOPS (в `.sops.yaml` репо нужно правило под `rendered/**/secret/*`). Валидация кредов (username/password) по режимам: **full-render** — обязательна (креды идут в рендер, рендер-хосту нужен age-ключ); **default** — выполняется, только если plaintext прочитался локально (есть ключ или креды в открытом `values.yaml`); при недоступном ключе рендер **не падает** — WARNING и продолжение (chart'овые `required`-guards поймают неполные креды на генерации в кластере). Селектор `namespaces` валидируется всегда — это не секрет.

**Слой** — stage (не платформенный, в отличие от rbac/networkpolicy): Secret физически живёт в ns проекта, поэтому `project` = проект stage, `destination.namespace` = сам ns — ровно как у обычных приложений, allowlist stage-AppProject покрывает их по определению.

`linkToDefaultSA: true` прописывает `imagePullSecrets` в ServiceAccount `default` ns — тогда все Pod'ы с этим SA наследуют секрет без правок чартов. **Caveat**: ArgoCD начинает управлять объектом `default` SA — при prune/delete Application `imagePullSecrets` вылетит из SA (пуллы сломаются до пересоздания Pod'ов). Opt-in; для чартов со стандартным `imagePullSecrets` в values предпочтительнее pod-level путь.

ServiceMesh (`projects/<stage>/servicemesh/*.yaml`) — Istio/mesh-ресурсы (Gateway, VirtualService, ServiceEntry, DestinationRule, AuthorizationPolicy, PeerAuthentication, RequestAuthentication, Sidecar) через произвольный чарт, указанный в `servicemesh/app.yaml` (`chartName` — имя папки в `charts/`, как у приложений; стандартно — [istio-resources](https://github.com/akopyanlabs/istio-resources)). **Каждый файл — отдельный релиз** (модель чарта: один release = mesh-конфиг одного сервиса), Application `<stage>-servicemesh-<имя файла>`, syncWave 4, prune default true:

```yaml
# projects/production/servicemesh/app.yaml
chartName: istio-resources        # charts/istio-resources в gitops-репо (vendored)
prune: false                      # опционально — как у остальных инфра app.yaml
```

```yaml
# projects/production/servicemesh/git.yaml — values istio-resources
namespace: production             # namespace ресурсов (default: "default")
ingress:
  name: git
  hosts: [git.example.com]
  gateways:
    - type: external
      gateway_selector: istio-ingress-gateway-external
      ports:
        - number: 443
          name: https
          protocol: HTTPS
          tls: {mode: SIMPLE}
  virtualservice:
    health: {enabled: true}
    http:
      - route:
          - destination: {host: gitea.production.svc.cluster.local, port: {number: 3000}}
```

Чарт вендорится в gitops-репо (`cp -r charts/istio-resources <gitops>/charts/`). Нет `chartName` или чарта нет — категория пропускается с сообщением (не ошибка). Полная справка по values — в README чарта.

Папка `servicemesh/manifests/` — raw YAML одним пакетом, без чарта: Application `<stage>-servicemesh-manifests` (directory source на `projects/.../servicemesh/manifests`; full-render раскладывает по `<kind>/` в `rendered/...`). SOPS-шифрованные манифесты поддержаны (дешифровка/перешифровка в full-render, plugin `sops` в default), шифрование — `argocd-render --encrypt projects/<stage>/servicemesh/manifests/`. Независима от values-файлов и `chartName`; syncPolicy из `app.yaml` применяется и к ней.

AppProject: поля AppProject (`sourceRepos`, `destinations`, `orphanedResources`, whitelist/blacklist и т.д.) через values чарта **не задаются** — AppProject генерирует `argocd-render` из `main.yaml` stage (см. [main.yaml](#main-yaml-stage)).

## Infra-приложения: размещение

Инфра-Application'ы (rbac, networkpolicy, kyvernopolicy) принадлежат **платформенному слою**: `project` = `argocd.root-project` (fallback `default`), `destination.namespace` = `argocd.root-namespace` (fallback `argocd-system`). Их allowlist — это allowlist root-проекта (управляется платформенно), поэтому stage-AppProject **не** получает argocd-system в destinations. Ресурсы инфры разворачиваются по своим namespaces (values/template), destination.namespace — bookkeeping. `<stage>-rbac` деплоится в кластер stage (`clusterName`/`server`), а компаньон `<stage>-argocd-rbac` — **всегда в домашний** (control-plane CR оператора; см. секцию ArgoCD RBAC). servicemesh — по namespace из values (ресурсы namespaced). namespace-категория и imagepullsecret — по имени namespace'а на **stage-слое** (ресурсы живут в ns проекта): project = проект stage, destination = сам namespace.

## Makefile

### Сборка

| Цель | Описание |
|------|----------|
| `make build` | Сборка под текущую платформу |
| `make build-linux-amd64` | Кросс-компиляция Linux x86_64 |
| `make build-linux-arm64` | Кросс-компиляция Linux ARM64 |
| `make build-darwin-arm64` | Кросс-компиляция macOS ARM64 |
| `make build-all` | Все три платформы |
| `make tidy` | `go mod tidy` |
| `make clean` | Удалить `build/` |

### Docker

| Цель | Описание |
|------|----------|
| `make image` | Docker-образ linux/amd64 |
| `make image-arm64` | Docker-образ linux/arm64 |
| `make image-all` | Оба Docker-образа |
| `make push` | Push amd64-образа в registry |
| `make push-arm64` | Push arm64-образа в registry |
| `make push-all` | Push обоих образов |

### Версионирование

`make release` читает целевую версию **из верхней записи CHANGELOG.md** (`## vX.Y.Z`) — так тег и CHANGELOG всегда согласованы. Защиты: отказ если тег уже существует, отказ если версия не больше текущей, интерактивное подтверждение `[y/N]` (или `CONFIRM=1` для CI).

| Цель | Описание |
|------|----------|
| `make current-version` | Показать текущую версию |
| `make tag-list` | Показать последние 10 тегов |
| `make release` | Релиз по версии из верхи CHANGELOG.md (рекомендуется) |
| `make release-patch` | Принудительный patch-bump v0.3.10 → v0.3.11 |
| `make release-minor` | Принудительный minor-bump v0.3.10 → v0.4.0 |
| `make release-major` | Принудительный major-bump v0.3.10 → v1.0.0 |
| `make patch` / `make minor` / `make major` | Обратная совместимость — алиасы для `release-*` |

Пример workflow:
```bash
# 1. Поправить код и добавить запись в CHANGELOG.md:
#       ## v0.4.1
#       ### Fixed
#       - ...
make release
# current: v0.4.0
# release: v0.4.1
# action:  commit + tag v0.4.1 + push (branch and tag)
# Proceed? [y/N] y
# Released v0.4.1

# Для CI (без подтверждения)
make release CONFIRM=1

# Кастомное сообщение коммита релиза
make release MSG="release v0.4.1: fix helm dep cache"

# Принудительный бамп (CHANGELOG не обновлён / нужен нестандартный шаг)
make release-minor   # v0.4.0 → v0.5.0

# Собрать Docker-образ с версией из тега
make image TAG=$(make current-version) push
```

### Переменные

| Переменная | По умолчанию | Описание |
|-----------|--------------|----------|
| `IMAGE` | `argocd-render` | Полный путь к Docker-образу |
| `TAG` | `latest` | Тег Docker-образа |
| `VERSION` | git describe | Версия бинарника (автоматически из git-тега) |
| `BINARY` | `argocd-render` | Имя бинарника |
| `BUILDDIR` | `build` | Директория для сборки |

### Версионирование

Версия берётся из git-тега через `git describe --tags --always --dirty`:

```bash
# Посмотреть текущую версию
make current-version
# v0.1.0

# Список тегов
make tag-list

# Без тегов — хэш коммита
make current-version
# abc1234

# С тегом — semver
make patch && make current-version
# v0.1.1

# Незакоммиченные изменения — dirty
make current-version
# v0.1.1-dirty
```

## Зависимости

Рантайм (вызываются через CLI):
- `helm` — рендеринг чартов
- `sops` — шифрование/дешифрование секретов

Сборка:
- Go 1.24+
- Docker (для сборки образов)
