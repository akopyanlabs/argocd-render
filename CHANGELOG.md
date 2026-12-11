# Changelog

## v0.9.10

### Changed
- **imagepullsecret: default mode больше не требует age-ключ на рендер-хосте**. Раньше валидация кредов (username/password) всегда читала plaintext `secrets.yaml` локально — без ключа рендер падал. Теперь полная проверка кредов выполняется только когда plaintext доступен (ключ есть или креды в открытом `values.yaml`) или в **full-render** (там decrypt обязателен — креды идут в рендер). Без ключа в default mode рендер продолжается с WARNING: CMP расшифровывает в кластере, неполные креды поймают `required`-guards чарта на генерации. Селектор `namespaces` (не секрет) валидируется всегда

## v0.9.9

### Fixed
- **Ключ `argocdRBAC` в values rbac-категории зарезервирован**: гейт `argocdRBAC.enabled` управляет путём шаблонов per-Application (kube-api RBAC vs CR оператора) и выставляется argocd-render'ом через helm parameters. Пользовательский файл с этим ключом перевернул бы гейт `<stage>-rbac` (там нет `--set` поверх `-f`): kube-api RBAC тихо исчез с целевого кластера, CR оператора отрендерились на нём. Теперь присутствие ключа в любых файлах `rbac/` — ошибка рендера с именем файла-виновника
- **CR argocd-rbac-operator уезжали на целевой кластер**: категория `rbac/` рендерила kube-api RBAC и CR оператора одним Application'ом с destination кластера stage — при удалённом кластере (`clusterName`/`server`) CR (ArgoCDRole/ArgoCDProjectRole + Bindings) попадали туда, где ArgoCD их не читает, а оператор может быть вовсе не установлен (sync error «no matches for kind»). Теперь при наличии `argocdRoles` категория разворачивается в **два** Application: `<stage>-rbac` (kube-api RBAC → целевой кластер, как раньше) и `<stage>-argocd-rbac` (CR оператора → **домашний** кластер `https://kubernetes.default.svc`, namespace = root-namespace, project = root-project; `clusterName` не применяется). Развязка — гейт `argocdRBAC.enabled` в чарте (default mode — через `helm.parameters`, full-render — через раздельные values; пользователи этот ключ не пишут). Конфиг не меняется: один ключ `argocdRoles` — argocd-render разложит по кластерам сам. Миграция: после перерендера при prune=true ArgoCD сам удалит stale CR оператора с целевого кластера; при prune=false — вручную. Заодно починен шаблон: ссылка users→`argocdUserRoles` при неопределённой библиотеке падала с криптичной helm-ошибкой вместо понятного «users reference undefined argocdUserRole»

### Added
- Новая инфра-категория **`imagepullsecret/`**: pull-секреты docker-регистри (`kubernetes.io/dockerconfigjson`) в namespace'ах стейджа. Механика «средствами Argo»: чарт рендерит один Secret **без `metadata.namespace`**, argocd-render создаёт **по Application на namespace** (`<stage>-imagepullsecret-<ns>`, syncWave 1 — до apps), все смотрят на один каталог с общим SOPS `secrets.yaml` (креды без дублирования). `namespaces: ALL` (все ns из `namespaces/`) или явный список — fail-closed валидация против объявленных ns. Слой — stage (project/destination = проект stage и ns, allowlist stage-AppProject покрывает по определению). Default mode — plugin `sops` (CMP расшифровывает в кластере, креды не попадают в rendered-репо), full-render — per-ns каталоги с перешифровкой SOPS. Опция `linkToDefaultSA` прописывает секрет в SA `default` ns (opt-in, caveat про prune в README). Шаблон `templates/imagepullsecret.yaml` чарта kubernetes-resources; категория добавлена в `--init`; **CMP-скрипты не тронуты**

## v0.9.8

### Added
- Лейбл **`argocd-render-version`** на всех сгенерированных CR (Application, AppProject) — версия тулзы, сгенерировавшей манифест (значение = git describe при сборке; dev-сборки — `dev`). Фильтр: `kubectl get applications -A -l argocd-render-version=v0.9.8`. Rendered-ресурсы чартов не метятся (лейблы принадлежат чарту; обновление тулзы не создаёт дифф по дереву рендера)

## v0.9.8

### Added
- **`namespace:` per-entry override в `sourceRepos`**: каждая запись может указать namespace, где живёт её bootstrap-Application и создаются child-Applications на целевом кластере (для чужих репо — выделенный ns вместо argocd-system, не входящий в контрол-плейн). Дефолт — root-namespace. Указанный ns должен существовать на целевом кластере, быть в AppProject destinations (объявлен в `namespaces/`) и просматриваться ArgoCD целевого кластера (applications-in-any-namespace)

### Fixed
- **bootstrap-ы перезаписывали друг друга**: записи `sourceRepos` с одним url (разные path/branch) давали одинаковое имя CR — вторая перезаписывала первую. Теперь имя bootstrap'а **всегда** содержит digest записи (`url|branch|path|namespace`, 8 hex) — независимо от количества записей: имя детерминировано содержимым, стабильно при перестановке списка, добавление записей никогда не переименовывает уже созданные. Точный дубль записи — ошибка рендера

- **repo-bootstrap: namespace-и перепутаны**: `metadata.namespace` (где живёт CR) и `destination.namespace` (куда деплоятся child-Applications) получали одно значение — `projectNamespace` или имя stage (например, `home-s19`/`int-rvc`), которых нет то на одном, то на другом кластере. Теперь раздельно: `metadata.namespace` = root-namespace (**домашний** кластер, где ArgoCD создаёт CR), `destination.namespace` = `projectNamespace` (пер-entry `namespace:` в sourceRepos; дефолт root-namespace) — **целевой** кластер

### Changed
- **Инфра-приложения (rbac/networkpolicy/kyvernopolicy) принадлежат платформенному слою**: `project` = `argocd.root-project` (fallback `default`; раньше мог быть пустым) и `destination.namespace` = `argocd.root-namespace` (fallback `argocd-system`) вместо `default`. Их разрешения определяются root-проектом (платформенным), поэтому stage-AppProject **не** получает argocd-system в destinations. Приложение stage'а без argocd-rbac-секций, но с infra-каталогами больше не добавляет лишних прав проекту. servicemesh не затронут (namespace из values). Миграция: перегенерация обновит infra-Application'ы (project/destination); убедитесь, что root-AppProject разрешает destination `{argocd-system}` (платформенная настройка)

## v0.9.7

### Changed
- **Breaking**: repo-bootstrap Application получил имя с префиксом stage: `<stage>-<repo>-bootstrap` (раньше CR внутри файла назывался `<repo>-bootstrap`, хотя файл был `<stage>-<repo>-bootstrap.yaml`). Имя CR теперь всегда совпадает со stem'ом файла и устраняет коллизию: два stage'а, ссылающиеся на один внешний репо, больше не перезаписывают CR друг друга. Миграция: после первого рендера разово удалить из кластера legacy-CR `<repo>-bootstrap` (app-of-apps с prune=false их не подчистит)

## v0.9.6

### Fixed
- CMP (`sops-generate.sh`): **values.yml не подхватывался никогда** — fallback `add_src "values.yaml" || add_src "values.yml"` был мёртвым кодом (`add_src` возвращает 0 даже для отсутствующего файла, поэтому правая часть `||` не выполнялась). Каталог приложения только с `values.yml` рендерился без базовых values. Заменено на явные `if -f values.yaml / elif -f values.yml` (в обеих ветках: single-env и multi-env)

### Added
- **Chart-слой values/secrets**: `charts/<chart>/values-*.yaml|yml` (доп. дефолты чарта) и `charts/<chart>/secrets*.yaml|yml` (SOPS-секреты чарта) применяются автоматически ко всем приложениям чарта во всех режимах. Приоритет: `chart values.yaml` → `chart values-*` → `chart secrets*` → app `values.yaml` → app `values-*` → `secrets.yaml` → `--set`. Full-render: chart-файлы идут в `-f` до merged-values (secrets дешифруются локально); default: chart extras дописываются в `helm.valueFiles` (native helm-source chart-secrets не поддерживает); CMP (`sops-generate.sh`): `-f $CHART_DIR/values-*` + `-f $CHART_DIR/secrets*`. Приложение чарта с `secrets*` автоматически становится plugin-приложением (default → plugin sops; full-render → re-encrypt rendered Secret'ов + plugin), т.к. ванильный ArgoCD не дешифрует. Требуется sidecar ≥ v0.9.6
- **`clusterName` в main.yaml**: деплой по имени кластера, зарегистрированного в ArgoCD (`argocd cluster list`). При заданном `clusterName` все destination переключаются на `{name: <clusterName>, namespace}` без `server` (ArgoCD запрещает оба поля): Applications приложений, инфра-Application, repo-bootstrap и AppProject destinations. Приоритет: `clusterName` > `server` (server при этом игнорируется для дестинаций); без `clusterName` — server-based как раньше. Name-based AppProject destinations требуют ArgoCD ≥ 2.4
- **`extraDestinations` в main.yaml**: дополнительные destination AppProject без генерации namespace-Application — деплой в неймспейсы, которые stage не владеет (например, kube-system). Дописываются после автосгенерированных (dedupe); entry без `server`/`name` наследует режим stage (`clusterName` → name-based); entry без `namespace` — ошибка рендера

## v0.9.5

### Fixed
- **Удалённый stage оставлял сироты**: очистка артефактов несуществующих stage'ей работала только в full-render без `--stage` — в default-режиме Application'ы удалённого stage'а оставались в `rendered/argocd/applications/` (ArgoCD продолжал их синкать), при `--stage` не чистилось ничего. Теперь очистка (Applications + AppProject + `rendered/<stage>/`) выполняется при **любом** рендере: keep-set — актуальный список stage'ей из `projects/`, удаляются только сироты, живые stage'и не трогаются
- **`--app` удалял соседей**: пер-stage очистка удаляла все Application/каталоги, не отрендеренные в этом запуске — `argocd-render --stage X --app forgejo` стирал Application'ы остальных приложений stage. Теперь keep-set при `--app` — все приложения, существующие в каталоге stage: соседей фильтр не трогает, удаляются только приложения, убранные из каталога

## v0.9.4

### Added
- Несколько values-файлов у приложения: `values-<имя>.yaml/.yml` рядом с базовым `values.yaml` мержатся поверх него в алфавитном порядке имён (приоритет: chart → values.yaml → values-*.yaml → secrets.yaml → --set). Оба режима: full-render мержит локально, default дописывает файлы в `source.helm.valueFiles` (включая multi-source/mixed — в первую source)
- CMP (`sops-generate.sh`, single-env): `values-*.yaml` включены в `-f` цепочку в том же порядке (base → values-* a→z → secrets*) — plugin-рендер SOPS-приложений согласован с full-render. Multi-env (`VALUES_ENV`) без изменений: env-скоупинг, несовпадающие `values-*` игнорируются

## v0.9.3

### Fixed
- CMP (`sops-generate.sh`): в гибридных приложениях (chartName + `manifests/` + `secrets.yaml`) raw-манифесты **склеивались с последним helm-документом** — вывод `helm secrets template` не заканчивается `---`, а сепаратор ставился только после каждого манифеста. Тело raw.yaml (например, `spec` VirtualService) приклеивалось к последнему документу чарта (франкенштейн: `kind: ConfigMap` c `spec:` внутри). Теперь `---` ставится **перед** каждым аппенденным манифестом

### Added
- CMP: версия скрипта — `sops-generate.sh --version` (stdout) и баннер `[sops-cmp] cmp-sops <ver>` в логах каждого generate. Версия запекается при сборке образа: `docker build --build-arg CMP_SOPS_VERSION=$(git describe --tags --always) tools/cmp-sops/` (без build-arg — `dev`). Позволяет понять, какая версия sidecar'а деплоена в кластере (частая причина «фичи не работают» — устаревший образ CMP)

## v0.9.1

### Fixed
- servicemesh: namespace резолвился только из values-файла и жёстко падал в `default` — теперь цепочка `namespace` values-файла → `namespace` из `servicemesh/app.yaml` (категорный дефолт, новый ключ) → `default`. Применяется к helm release namespace (full-render) и `destination.namespace` всех servicemesh-Application, включая пакет `manifests/`

## v0.9.0

### Added
- `servicemesh/manifests/` — raw YAML одним пакетом: отдельный Application `<stage>-servicemesh-manifests` (syncWave 4, directory source на `projects/<stage>/servicemesh/manifests`; full-render раскладывает по `<kind>/`). SOPS-манифесты поддержаны (перешифровка в full-render, plugin `sops` в default, `--encrypt` по папке). Не требует chartName — работает без чарта вообще; syncPolicy из `servicemesh/app.yaml` применяется

## v0.8.0

### Added
- Новая инфра-категория **`servicemesh/`**: Istio/mesh-ресурсы через произвольный чарт. `servicemesh/app.yaml` задаёт `chartName` (имя папки в `charts/`, как у приложений — стандартно istio-resources) и опциональную syncPolicy-кастомизацию. Каждый values-файл — отдельный релиз (Application `<stage>-servicemesh-<имя файла>`, syncWave 4, prune default true), namespace ресурсов из values `namespace` (default `default`). В обоих режимах. Нет `chartName`/чарта — категория пропускается с сообщением
- `--init`: в скелет stage добавлены директории `servicemesh/` и `kyvernopolicy/`

## v0.7.0

### Changed
- **Breaking**: упрощён контракт ArgoCD RBAC — маркер `argocd: true` и `argocdProjects: [{project, role}]` удалены. Теперь и для пользователей, и для групп — единый ключ `argocdRoles` (скаляр или список); для групп AppProject подставляется автоматически из имени stage (было: явный `project:`). Миграция: `argocd: true` + `argocdProjects: [{project: <stage>, role: X}]` → `argocdRoles: X`

## v0.6.2

### Added
- Цветной вывод в терминале: зелёный — успешные операции (Rendered/Application/Created/Encrypted/Decrypted/Done), красный — ошибки (ERROR/FAILED), жёлтый — предупреждения и пропуски (WARNING/SKIP/Skip/Removed). Цвета включаются только для интерактивного терминала: пайпы, редиректы и CI получают чистый текст; отключение — `NO_COLOR=1` или `TERM=dumb`

### Fixed
- rbac-Application (default-режим): `helm.parameters` (`argocdStage`/`argocdNamespace`) добавлялись безусловно — у проектов без ArgoCD RBAC (ни одного `argocd: true`) в Application появлялись неиспользуемые параметры. Теперь параметры (и инжект values в full-render) добавляются только при фактическом использовании ArgoCD RBAC

## v0.6.1

### Changed
- **Breaking**: секция values `clusterPolicies` переименована в `kyvernoClusterPolicies` — симметрично `kyvernoPolicies` (v0.6.0). Миграция: переименовать ключ в `projects/<stage>/kyvernopolicy/*.yaml`. Старый ключ молча игнорируется
- Chart kubernetes-resources: version 0.5.0 → 0.6.0

## v0.6.0

### Added
- **ArgoCD RBAC через [argocd-rbac-operator](https://github.com/argoproj-labs/argocd-rbac-operator)**: доступы kube-api и ArgoCD определяются в одном месте — в `projects/<stage>/rbac/*.yaml`. Маркер `argocd: true` у пользователя/группы включает генерацию CR оператора:
  - `argocdProjectRoles` (библиотека ролей для групп) → ArgoCDProjectRole + ArgoCDProjectRoleBinding с агрегированными субъектами (`appProjectRef` + `groups`); доступ строго внутри AppProject. Типовые роли **встроены в чарт** и доступны во всех проектах без определения: `viewer` (read-only приложений), `developer` (read-only приложений + репозиториев), `admin` (полный контроль в пределах проекта); локальная секция с тем же именем переопределяет встроенную (rules заменяются целиком)
  - `argocdUserRoles` (библиотека ролей для пользователей) → ArgoCDRole + ArgoCDRoleBinding (subject `kind: sso`); правила глобальные, objects явно с проектом (`<project>/*`)
  - группы привязываются к проектам через `argocdProjects: [{project, role}]`, пользователи — через `argocdRoles: [имена]`
  - CR создаются в `argocd.root-namespace` (где живут AppProjects), имена ролей префиксуются именем stage — одинаковые роли разных stage не конфликтуют
  - fail-closed: ссылка на несуществующую роль — ошибка рендера; роль без субъектов не рендерится
  - оба режима: full-render инжектит `argocdStage`/`argocdNamespace` в values, default-режим передаёт их через `helm.parameters` rbac-Application

### Changed
- Chart kubernetes-resources: version 0.4.0 → 0.5.0 (новый шаблон argocd-rbac.yaml)
- **Breaking**: секция values `policies` (namespaced Kyverno Policy) переименована в `kyvernoPolicies` — симметрично `clusterPolicies`, имя `policies` было слишком общим. Миграция: переименовать ключ в `projects/<stage>/kyvernopolicy/*.yaml`
- README: секция RBAC в values исправлена — обёртка `rbac:` не работала (чарт читает плоские `users`/`groups`/`clusterRoles`)

## v0.5.3

### Added
- kubernetes-resources: опциональные `annotations` и `labels` для Kyverno-политик (`clusterPolicies`/`policies` values) — аннотации `policies.kyverno.io/*` (title, category, severity, description) попадают в PolicyReport и `kubectl describe`
- values-пример чарта: политика `restrict-external-ips` (блокировка `Service.spec.externalIPs`, MITM-вектор CVE-2020-8554) + `background: true`
- README: best practices GitOps policy-as-code (Audit → Enforce через Git, PolicyReport, syncWave при деплое самого Kyverno)

### Changed
- Chart kubernetes-resources: version 0.3.0 → 0.4.0 (изменений argocd-render нет — только чарт и документация)

## v0.5.2

### Added
- Application `<stage>-kyvernopolicy` получает аннотацию `argocd.argoproj.io/compare-options: ServerSideDiff=true,IncludeMutationWebhook=true` (оба режима). Kyverno-политики мутируются admission-webhook'ами — без server-side diff ArgoCD показывает вечный drift на этих ресурсах

## v0.5.1

### Changed
- Kyverno-инфра: директория stage `projects/<stage>/kyverno/` переименована в `kyvernopolicy/` (по аналогии с `networkpolicy/`). Соответственно переименованы Application `<stage>-kyverno` → `<stage>-kyvernopolicy`, выходной каталог `rendered/<stage>/kyverno` → `rendered/<stage>/kyvernopolicy` и release name. Секции values чарта (`clusterPolicies`/`policies`) не изменились. Миграция: переименовать директорию в gitops-репозитории; старый Application `<stage>-kyverno` удалить из кластера (cleanupStaleApps сделает это при следующем рендере)

## v0.5.0

### Added
- **Гибридный режим**: приложение может состоять из helm-чарта (`chartName`), raw-манифестов (`manifests/`) или обеих частей сразу. Состав определяется структурой, без флагов. Default mode: raw-only → directory-source Application на `projects/.../manifests`; helm+raw → multi-source Application (`sources`: helm + directory). Full-render: обе части льются в `rendered/<stage>/apps/<app>/<kind>/` (один directory-source Application). Коллизия одинаковых kind+name между helm-рендером и manifests/ — ошибка рендера
- **SOPS в raw-манифестах**: SOPS-зашифрованные Secret-манифесты в `manifests/` дешифруются при рендере и перешифровываются в full-render (тот же цикл, что у helm-секретов); в default mode генерируется Application с `plugin: {name: sops}` на `manifests/`
- **Kyverno-политики в чарте kubernetes-resources**: секции `clusterPolicies` (ClusterPolicy) и `policies` (namespaced Policy) из новой директории `projects/<stage>/kyverno/`. Отдельное Application `<stage>-kyverno` (syncWave 3, после networkpolicy, до приложений), prune по умолчанию true, кастомизация через `kyverno/app.yaml`
- **Orphaned resources мониторинг**: ключ `orphanedResources` (`warn`, `ignore`) в `main.yaml` stage → `spec.orphanedResources` AppProject
- CMP sidecar (`sops-generate.sh`): комбинированные приложения (app.yaml + manifests/) — raw-манифесты дописываются в вывод после helm-рендера, зашифрованные дешифруются через `sops -d`

### Changed
- Chart kubernetes-resources: version 0.2.0 → 0.3.0 (шаблоны kyverno.yaml, project.yaml + orphanedResources)
- kubernetes-resources: ClusterRole рендерится с префиксом имени `cr-<name>` — ключ в секции `clusterRoles` задаётся без префикса (миграция: убрать префикс из ключей `clusterRoles`, ссылки в `users`/`groups`/`serviceAccounts` остаются с `cr-`)
- Skip-сообщение рендера приложений: `chart not found` → `no chart and no manifests/` (приложение без chartName и manifests/ пропускается)
- README: секция values для AppProject переписана — `project:`-обёртка в values никогда не работала (AppProject генерируется из main.yaml); добавлена документация гибридного режима, kyverno, orphanedResources

## v0.4.4

### Added
- kubernetes-resources: создание объектов ServiceAccount (templates/serviceaccount.yaml) из секции `serviceAccounts`. Раньше секция использовалась только для RBAC bindings (`subjects` ссылались на SA, который должен был существовать); теперь любая запись автоматически создаёт SA-объект в `saNamespace`. Поддержка: `labels`, `annotations` (IRSA/WIF и т.п.), `imagePullSecrets`, `automountServiceAccountToken`
- SA попадает в существующее rbac-Application (syncWave 1, после namespaces wave 0) — изменения argocd-render не требуются

### Changed
- Chart kubernetes-resources: version 0.1.0 → 0.2.0

## v0.4.3

### Fixed
- `helm dep build` падал с `401 Unauthorized` / `no cached repository` несмотря на то, что helm-repo-sync успешно материализовал credentials. Корень: после перехода на per-project кэш helm dep build читал дефолтный путь и не находил per-project файл. Теперь helm-repo-sync печатает путь в stdout, а `sops-generate.sh` передаёт его в `helm dep build --repository-config=<path>`
- Информативные ошибки `helm dep build`: `dep_hint()` парсит типичные причины (401/403, no cached repository, no repository definition) и выдаёт конкретный cause + fix вместо дампа сырого stderr helm
- **Кэш не инвалидировался при изменении `sourceRepos`** (TTL до 24ч). Оператор убирал репо из AppProject, но приложение продолжало деплоиться со старыми credentials до истечения TTL. Теперь кэш инвалидируется мгновенно по `resourceVersion` AppProject: helm-repo-sync хранит `.rv` файл рядом с repositories.yaml; если resourceVersion AppProject изменился — полный rebuild, даже если TTL не истёк. AppProject GET выполняется всегда (fail-closed при сбое)

### Security
- helm-repo-sync: фильтрация repository-Secret'ов по AppProject `spec.sourceRepos`. Раньше читались все repository-Secret'ы cluster-wide (credential leak: приложение проекта A получало доступ к приватным helm-репо проекта B); теперь материализуются только credentials репозиториев, разрешённых в AppProject текущего приложения (`ARGOCD_APP_PROJECT_NAME`). Per-project кэш `repositories-<project>.yaml` изолирует проекты
- helm-repo-sync: валидация `Chart.yaml` dependencies против sourceRepos (флаг `--chart`). Если в `dependencies:` найден helm-репо URL, не разрешённый в AppProject (включая публичные) — helm-repo-sync падает (fail-closed), dep build не запускается. Закрывает bypass, присущий CMP sidecar (раньше `helm dep build` тянул любой URL из Chart.yaml без проверки)
- helm-repo-sync: fail-closed при отсутствии AppProject, пустом `sourceRepos` или ошибке K8s API (нет allowlist → нет credentials)

### Changed
- RBAC helm-repo-sync: +`get appprojects` в namespace ArgoCD (для чтения `spec.sourceRepos`)
- `sops-generate.sh` передаёт `--chart "$CHART_DIR"` в helm-repo-sync
- Кэш `repositories.yaml` стал per-project (`/tmp/helm-config/repositories-<project>.yaml`)
- Matching URL — точное совпадение; спецзначение `*` разрешает любой URL

### Limitations
- Транзитивные subchart-зависимости не валидируются (не видны в верхнем Chart.yaml). Для полного контроля используйте vendored зависимости (`charts/*.tgz`)
- Devops должен прописать `sourceRepos` во все AppProject, чьи приложения используют helm-зависимости (через `projectSourceRepos` в main.yaml argocd-render, см. v0.4.2)

## v0.4.2

### Added
- main.yaml: поле `projectSourceRepos` — список helm-репозиториев (plain URL-строки), попадающих в AppProject `spec.sourceRepos`. Раньше `sourceRepos` AppProject содержал только `repoUrl` stage; теперь к нему добавляются URLs из `projectSourceRepos` (с дедупликацией). Решает ошибку доступа для Applications на native `source.helm`, зависящих от helm-репозиториев. Не коллидирует с полем `sourceRepos` (git-репо для bootstrap-Applications, формат `{url, branch, path}`)

## v0.4.1

### Changed
- `make release` теперь читает целевую версию из верхней записи `CHANGELOG.md` (`## vX.Y.Z`), а не делает patch-bump по умолчанию. Тег и CHANGELOG больше не могут рассинхронизироваться (корень повторявшейся проблемы с лишними тегами). Защиты: отказ если тег уже существует, отказ если CHANGELOG-версия не больше текущего тега, интерактивное подтверждение `[y/N]` (`CONFIRM=1` для CI). Явные `make release-patch`/`-minor`/`-major` сохранены как escape hatch для принудительного бампа

### Added
- CI: `helm-repo-sync` (CMP sidecar tool) собирается в релизе наравне с `argocd-render` — три платформы (linux/amd64, linux/arm64, darwin/arm64), артефакты `.tar.gz` + `.sha256` попадают в тот же GitHub Release. Кэш setup-go отключён (helm-repo-sync — отдельный go-модуль без общего `go.sum` с корнем)
- Имена артефактов теперь включают версию: `argocd-render-v0.4.1-linux-amd64.tar.gz`, `helm-repo-sync-v0.4.1-linux-amd64.tar.gz` (раньше версии в имени не было)
- `helm-repo-sync --version` — выводит версию (инъектируется через `-ldflags -X main.appVersion`, как в `argocd-render`)

## v0.4.0

### Added
- **CMP sidecar для ArgoCD repo-server** (`tools/cmp-sops/`) — рендерит helm-чарты с on-the-fly дешифровкой SOPS-секретов прямо в кластере. argocd-render помечает приложения с `secrets*.yaml` как `source.plugin: {name: sops}`, и этот sidecar выполняет фактический рендер
  - `sops-generate.sh` — CMP-генератор: три режима (argocd-render / standard helm / full-render), multi-env и single-env values, helm dep build с retry
  - `Dockerfile` — образ на базе `argocd:v3.4.4` с sops/helm/helm-secrets/yq
  - README по подключению (RBAC через `repoServer.rbac`, CMP plugin config, SOPS_AGE_KEY)
- **`helm-repo-sync`** (`tools/cmp-sops/helm-repo-sync/`) — Go CLI, закрывает архитектурное ограничение ArgoCD v3 (CMP sidecar не получает repository-credentials). Читает ArgoCD repository-Secret'ы (`type: helm`, не OCI) через in-cluster Kubernetes API и пишет helm-совместимый `repositories.yaml`. TTL-кэширование, base64-декодирование данных Secret'ов, atomic-write (0600), credentials не логируются
- Утилиты локального шифрования SOPS (`tools/sops/`) — `make encrypt/decrypt` + пример `.sops.yaml`

### Changed
- Структура `tools/` перегруппирована: `tools/cmp-sops/` (образ sidecar) и `tools/sops/` (локальные утилиты)
- `tools/repo-sync` → `tools/cmp-sops/helm-repo-sync`; бинарник, Go-модуль, log-префикс и env-var'ы (`CMP_HELM_REPO_SYNC_*`) переименованы для консистентности
- `tools/Dockerfile.sops-cmp` → `tools/cmp-sops/Dockerfile`
- В `sops-generate.sh` env-var `ARGOCD_ENV_APP_ENV` → `ARGOCD_ENV_VALUES_ENV` (значение в `source.plugin.env`: `APP_ENV` → `VALUES_ENV`)
- Убраны избыточные флаги `--repository-cache`/`--repository-config` из `helm dep build` — helm берёт пути из `HELM_CACHE_HOME`/`HELM_CONFIG_HOME`; путь `repositories.yaml` приведён к канону helm (`/tmp/helm-config/repositories.yaml`)
- Удалён `tools/repo-rbac.example.yaml` — RBAC описан в README через `repoServer.rbac` чарта `argo-cd`

### Breaking changes
- Application CR с `source.plugin.env: APP_ENV` нужно переименовать в `VALUES_ENV`
- Образ CMP sidecar меняет тег/расположение (Dockerfile переехал в `tools/cmp-sops/`)

## v0.3.11

### Changed
- Makefile: секция версионирования переписана. Общая функция `_release` (commit + tag + push с guard'ом на существующий тег) вместо трёх копий логики. Добавлены явные цели `release-patch` / `release-minor` / `release-major`; `release` = алиас для `release-patch`; `patch`/`minor`/`major` сохранены как алиасы для обратной совместимости. Защита от двойного релиза: если тег уже существует — `make release-*` падает с понятной ошибкой

## v0.3.10

### Added
- Флаг `--clean` — автономная команда для очистки артефактов `helm dep` и кэша рендера. Удаляет по каждому чарту всю папку `charts/` (vendored `.tgz` и распакованные subcharts), `Chart.lock` и `.dep.md5`, плюс глобальный `.render-cache/`. Выполняет очистку и завершается, рендер не запускается. Удобно, когда `helm dep build` тащит устаревшие зависимости или кэш повредился

## v0.3.9

### Changed
- Дефолт `prune` теперь зависит от типа ресурса. Раньше все Application CR получали `prune: true`, что опасно для инфраструктуры — automated prune удаляет любой ресурс, пропавший из манифеста (PVC, Secret, namespace со всем содержимым). Теперь:
  - **namespace** → `prune: false` (защита от удаления неймспейса с данными)
  - **приложения** (`apps/`) → `prune: true` (как и раньше — устаревшие ресурсы очищаются)
  - **rbac, networkpolicy** → `prune: true` (без изменений)
  - **repo bootstrap** → `prune: false` (хардкод, без изменений)
- Явное значение `prune` в `app.yaml` всегда перекрывает дефолт — приоритет конфига сохранён
- `applyAppSettings` получил третий параметр `defaultPruneOverride *bool` для пиннинга дефолта per-category

## v0.3.8

### Added
- AppProject передаёт все resource whitelist/blacklist (`clusterResourceWhitelist`, `clusterResourceBlacklist`, `namespaceResourceWhitelist`, `namespaceResourceBlacklist`) из `main.yaml` stage в шаблон проекта

## v0.3.7

### Changed
- `--encrypt`/`--decrypt` обрабатывают **только файлы секретов** (имя начинается с `secrets`, `.yaml`/`.yml`). Остальные YAML (`app.yaml`, `values.yaml`, `.sops.yaml`) больше не трогаются — раньше шифрование по папке приложения ломало метаданные, которые рендер читает как открытый текст. Поддерживается несколько `secrets*` файлов в одной папке (`secrets.yaml`, `secrets-db.yml` и т.п.)
- В выводе `--encrypt`/`--decrypt` показывается корректный относительный путь к файлу (раньше мог быть пустым)
- При отсутствии `secrets*` файлов выводится `No secrets* files found`

## v0.3.6

### Fixed
- AppProject-файлы (`rendered/argocd/projects/<stage>.yaml`) больше не затираются при рендере нескольких стейджей: `renderProject` перестал вызывать `os.RemoveAll` для общей директории проектов в каждом стейдже. Раньше выживал только AppProject последнего отрендеренного стейджа
- Корректный выбор свежесгенерированного файла проекта (из kind-поддиректории) вместо уже записанных проектов соседних стейджей — устранена гонка, когда имя внутри YAML не совпадало с именем файла
- AppProject генерируется **для каждого стейджа всегда** — убран жёсткий триггер по `namespaceResourceWhitelist`/`sourceRepos` в `main.yaml`. Раньше стейдж без этих полей не получал AppProject
- Гарантирован непустой `sourceRepos`: если `repoUrl` стейджа пуст, берётся `argocd.root-repo-url` из config (шаблон `project.yaml` рендерится только при непустом `sourceRepos`)
- Cleanup устаревших AppProject: при рендере всех стейджей удаляются `projects/<stage>.yaml` для стейджей, которых больше нет. Работает в обоих режимах, не срабатывает при фильтре `--stage`
- Корневой AppProject не генерируется: стейдж, имя которого **точно совпадает** со значением `argocd.root-project` из config, пропускается в `renderProject` (ни AppProject, ни Application CR для него не создаются). Устаревший файл такого стейджа также удаляется cleanup
- Убрана генерация Application CR `*-project.yaml` для каждого стейджа: раскатка AppProject теперь лежит на едином bootstrap-Application (deployed ansible'ом через multi-source на `rendered/argocd/projects`). AppProject-файлы в `rendered/argocd/projects/<stage>.yaml` продолжают генерироваться как обычно. Устаревшие `*-project.yaml` удаляются cleanup, т.к. `project` больше не попадает в `activeApps`

## v0.3.5

### Fixed
- Команда `--init` теперь корректно работает со стейджем, переданным через флаг `--stage`: `argocd-render --init --stage sft-prod` создаёт стейдж вместо падения в обычный рендер
- Комбинация `--init --init-config --stage <name>` создаёт и `projects/root-project.yaml`, и стейдж (раньше после `--init-config` обработка прерывалась, и стейдж не создавался)
- `cmdInitConfig` больше не вызывает `os.Exit` в составе init-потока: при существующем `root-project.yaml` выводится предупреждение и инициализация продолжается. Поведение одиночного `--init-config` (включая `exit 1` при повторе) сохранено
- Удалён мёртвый дублирующий блок обработки `--init`

### Added
- Примеры `--init --stage test` и `--init --init-config --stage test` в справку (`--help`)

## v0.3.4

### Added
- Поддержка `.yml` расширения для всех YAML-файлов (`main`, `app`, `values`, `secrets`, `root-project`): автоматически выбирается существующий файл, приоритет `.yaml`
- Хелперы `yamlPath`, `yamlChartRelPath`, `chartValuesFile` для определения расширений и путей

### Fixed
- Пути в `valueFiles` теперь строятся относительно chart path (через `../../projects/...`), чтобы ArgoCD корректно резолвил файлы вне директории чарта
- В `valueFiles` первым добавляется `values.yaml`/`values.yml` из чарта, затем values из проекта
- Поддержка `values.yml` в chart dir (раньше жёстко прописывался `values.yaml`)

## v0.3.3

### Added
- Поддержка `app.yaml` для кастомизации инфраструктурных приложений (namespace/rbac/networkpolicy)
