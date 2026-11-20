# Spawnpoint: Projektumfang und Spezifikation

Status: Entwurf, Stand 04.10.2026 (Prototyp-Befunde eingearbeitet)
Zweck dieses Dokuments: Einstieg für eine Code-Session (Agentic Coding). Enthält Kontext, Architektur, CRDs, API, Updater, Meilensteine, Teststrategie, harte Regeln für den Agenten und offene Punkte.

\---

## 1\. Kontext

Spawnpoint ist ein Dienst im eigenen RKE2-Cluster, der Gameserver (zunächst CS2) auf Anfrage bereitstellt. Er verhält sich gegenüber Konventix wie ein Cloud-Provider: Konventix least Server über eine API und kennt weder Agones noch Kubernetes.

Umgebung:

* **Konventix** (Laravel 13, modular): Das Modul **GameOps** enthält das Interface `ServerProvider` mit dem Treiber `SpawnpointDriver` sowie den `MatchHandler` mit TMT2-Treiber. Das Modul **Competition** kennt weder Spawnpoint noch TMT2.
* **RKE2-Cluster** mit **Agones** (GameServer, Fleet, GameServerAllocation), **Ceph RBD** über ceph-csi (Copy-on-Write-Klone aus VolumeSnapshots), **TMT2** (Match-Lebenszyklus, spricht per RCON und Log-HTTP mit den CS2-Servern).
* **CS2-Image:** `joedwards32/cs2` (Spieldateien ca. 60 GB unter `/home/steam/cs2-dedicated`, Konfiguration per Env, Hooks `pre.sh`/`post.sh`).
* **Auth-Infrastruktur:** Authentik (OIDC), Vault.
* **Steam:** Ein eigenes Steam-Konto des Vereins mit Web-API-Key. Spawnpoint erzeugt und verwaltet die GSLTs selbst über das `IGameServersService`.

Rahmenbedingungen:

* Keine Mandantenfähigkeit. Ein Betreiber, ein Cluster.
* LAN-Größenordnung (SXLAN, ca. 160 Plätze), aber saubere Schnittstellen für spätere Erweiterung (Matchmaking, Fun-Server, On-Demand-Skalierung).
* Entwicklung zu 100 % per Agentic Coding. Go und kubebuilder sind für den Betreiber neu, deshalb tragen Tests und klare Regeln die Verifikation.

## 2\. Ziele und Nicht-Ziele

Ziele:

* Server über Templates anfordern (`cs2-competitive` statt Image und Env).
* Lease-Semantik mit TTL, Renew und Release. Hängende Server räumt Spawnpoint selbst auf.
* Asynchrones API-Modell mit Idempotenz und Events.
* Automatisierter Update-Pfad für die CS2-Spieldateien (Golden Snapshot, Verifikation, Rollout).
* Zugangsdaten pro Server (RCON, Server-Passwort) werden von Spawnpoint verwaltet und über das Lease ausgeliefert.
* GSLTs werden per Steam Web API bei Bedarf erzeugt und in einem Pool wiederverwendet. Konfiguriert wird nur ein Steam-Web-API-Key statt einzelner Tokens.

Nicht-Ziele (vorerst):

* Mandantenfähigkeit, Quotas pro Tenant, Abrechnung.
* Multi-Cluster und Placement über Standorte (API lässt dafür Platz über ein `placement`-Feld).
* Match-Logik. Die liegt in Konventix (Competition) und TMT2.
* Matchmaking.

## 3\. Architektur

```
Konventix (GameOps)                     RKE2-Cluster
+---------------------+   acquire     +--------------------------------------+
| ServerProvider      | ------------> | Spawnpoint API                       |
|  (SpawnpointDriver) | <------------ |   (REST, OpenAPI, OIDC, SSE/Webhook) |
+---------------------+   ready       |              |                       |
| MatchHandler (TMT2) |               |        ServerLease / ServerTemplate  |
+---------------------+               |        / GameBuild                   |
|        / SteamServerAccount (CRDs)   |
          |  create match             |              |                       |
          v                           | Spawnpoint Controller                |
        TMT2  <-- RCON, logs -->      |   Lease-, Template-, Build-Reconciler|
                     ^                |              | allocate              |
                     |                |              v                       |
                     +--------------- | Agones (Fleet, Allocation)           |
                                      |              | manages               |
                                      |              v                       |
                                      | CS2-Fleet: Pods (cs2 + sidecar)      |
                                      |              ^ CoW-Klon              |
                                      | Ceph RBD: Basis-PVC, VolumeSnapshots |
                                      +--------------------------------------+
```

Zusätzlich spricht der Controller mit der Steam Web API (`IGameServersService`), um die GSLTs zu verwalten.

Komponenten:

|Komponente|Aufgabe|
|-|-|
|API (Rolle `api`)|REST-Fassade, legt CRs an und liest sie. Kein eigener Zustand. Mehrfach skalierbar. Dazu interne Endpunkte für Pods (Token-Claim).|
|Status-Oberfläche (Rolle `ui`)|Nur lesende Statusseite für das LAN-Orga-Team (Abschnitt 13.1). Kein eigener Zustand, liest keine Secrets.|
|Controller (Rolle `controller`)|Reconciler für `ServerLease`, `ServerTemplate`, `GameBuild`, `SteamServerAccount`. Leader-Election. Einziger Halter des Steam-Web-API-Keys.|
|Sidecar|Läuft im CS2-Pod. Agones-SDK (`Ready`, `Health`), RCON-Bereitschaftsprüfung, hinterlegt das RCON-Passwort über den internen Endpunkt.|
|initContainer `token-claim`|Läuft im CS2-Pod vor dem Server. Holt beim internen API-Endpunkt ein GSLT und legt es für `pre.sh` ab.|
|Versionswächter|CronJob, prüft die Steam-Build-ID und legt bei neuer Version ein `GameBuild` an.|
|Build-Job|Kubernetes-Job mit steamcmd, aktualisiert das Basis-PVC. Wird vom Build-Controller gestartet.|

Deployment: ein Image, mehrere Rollen (`controller`, `api`, `ui`, Versionswächter), analog zum Konventix-Muster. Zustand ausschließlich in etcd (CRDs), keine eigene Datenbank.

Namespaces (Abschnitt 19 „Namespaces und Rancher-Projekte“): Spawnpoint selbst läuft in einem eigenen **Release-Namespace** (`spawnpoint`, dev `spawnpoint-dev`, Rancher-Projekt „Spawnpoint“): Deployments `controller`, `api`, `ui` mit ServiceAccounts, Services, Ingresses, NetworkPolicies, PodDisruptionBudget, die Leader-Election-Lease des Controllers, die Monitoring-Objekte, der CronJob des Versionswächters und die Secrets, die Spawnpoint liest (`spawnpoint-steam`, `spawnpoint-webhook`, Pull-Secret). Alles, was Spawnpoint verwaltet, liegt im **Spiel-Namespace** (`cs2`, dev `cs2-dev`, Rancher-Projekt „Gameservers“, Abschnitt 5). Jede Rolle bekommt den Spiel-Namespace als `--namespace`; was in den Release-Namespace gehört, nimmt sie aus dem eigenen Pod-Namespace (Downward API `POD_NAMESPACE`, Default von `--release-namespace`). Ein Helm-Release pro Umgebung (`charts/spawnpoint`, Wert `gameNamespace`, `docs/deployment.md`).

## 4\. Technologie-Stack

* Go (aktuelle stabile Version, im Repo pinnen)
* kubebuilder (v4-Layout) mit controller-runtime
* Agones Go-Clientset und CRD-Typen (Agones-Version pinnen, passend zum Cluster)
* Agones Go-SDK für den Sidecar
* API: OpenAPI-first, Codegenerierung mit `oapi-codegen` v2 (Strict-Server, `net/http`-ServeMux, M7), Validierung mit kin-openapi
* Auth: OIDC-Client-Credentials über Authentik (JWT-Validierung in der API mit `go-jose/v4`, M7)
* Steam Web API (`IGameServersService`) über einen kleinen eigenen HTTP-Client
* Metriken: Prometheus (controller-runtime-Metriken plus eigene)
* Tests: envtest, Table-Tests, Fake-Clients, kind mit Agones für E2E
* Distroless-Image, Deployment per GitOps (Rancher Fleet): Helm-Chart `charts/spawnpoint` als OCI-Chart auf registry.sxcs.de, ausgerollt per HelmOp (`docs/deployment.md`)

## 5\. Ressourcenmodell (CRDs)

API-Gruppe: `spawnpoint.sxcs.de`, Version `v1alpha1`.

Konventionen für alle vier CRDs:

* **Namespaced**, alle im Namespace der Gameserver, dem Spiel-Namespace (`cs2`, dev `cs2-dev`). Grund: Der Template-Reconciler setzt OwnerReferences vom Template auf den `Fleet`, und OwnerReferences über Namespaces hinweg sind nicht erlaubt. Credentials-Secrets, Token-Secrets, Build-Jobs, Verifikations-Pods, Basis-PVC, VolumeSnapshots, die LoadBalancer-Services pro GameServer und die ConfigMap `spawnpoint-cs2-entry` liegen im selben Namespace. Spawnpoint selbst (Controller, API, Status-Oberfläche, ihre Secrets) läuft dagegen im eigenen Release-Namespace (`spawnpoint`, Abschnitt 3): Wer die Gameserver sehen darf (Rancher-Projekt „Gameservers“), sieht damit weder den Steam-Web-API-Key noch das Webhook-Secret, und Spawnpoints eigene Workloads mischen sich nicht mit dem, was Agones verwaltet. Die RBAC-Rollen für die verwalteten Objekte liegen im Spiel-Namespace und sind an die ServiceAccounts im Release-Namespace gebunden.
* Status-Subresource, `status.conditions` als `[]metav1.Condition`, `status.observedGeneration`.
* `status.phase` als Enum mit den hier genannten Werten. Phasen sind eine Zusammenfassung, Entscheidungen im Code treffen Conditions und Felder.
* Validierung möglichst per OpenAPI-Schema und CEL (`x-kubernetes-validations`) direkt im CRD, ohne Admission-Webhook.
* Printer-Columns für `kubectl get` (Phase, wichtige Felder, Alter). Zeitpunkte in der Zukunft (`expiresAt` des Leases) als `type=string` (RFC 3339), weil kubectl künftige `date`-Werte als `<invalid>` anzeigt; `type=date` nur für vergangene Zeitpunkte wie das Alter. Kurznamen: `stpl` (ServerTemplate), `sl` (ServerLease), `gb` (GameBuild), `ssa` (SteamServerAccount).

### 5.0 Warum CRDs

* **Die CRDs sind die Datenbank.** Spawnpoint hat wenig Zustand, der sich selten ändert (einige Dutzend Leases, eine Handvoll Builds und Steam-Accounts). Dafür reicht etcd, es gibt kein Postgres mit Backup und Migrationen.
* **Jedes CRD bringt Reconciliation mit.** Der Controller gleicht Soll und Ist laufend ab, auch nach einem Absturz. Das trägt TTL, hängende Server, abgelaufene Tokens und halb fertige Builds.
* **Debugbarkeit:** `kubectl get serverleases,gamebuilds,steamserveraccounts` zeigt den Zustand ohne eigenes Admin-UI.
* **Nicht in etcd:** Metriken, Logs, Chat und große Daten. Ein Objekt ist auf etwa 1,5 MB begrenzt, und etcd ist nicht für hohe Schreibraten gedacht.
* **Kosten:** Beim Wechsel von `v1alpha1` auf `v1` mit Feldumbauten werden Conversion-Webhooks nötig. Filtern geht nur über Labels, Joins gibt es nicht. Jedes CRD ist ein weiterer Reconciler, der geprüft werden muss.

### 5.1 ServerTemplate

Beschreibt eine Server-Variante. Ein Template gehört zu genau einem Agones-`Fleet`, den der Template-Reconciler verwaltet.

```yaml
apiVersion: spawnpoint.sxcs.de/v1alpha1
kind: ServerTemplate
metadata:
  name: cs2-competitive
spec:
  game: cs2
  buildPolicy: auto          # auto | manual
  promotedBuild: ""          # optional, GameBuild für buildPolicy manual (gesetzt per promote)
  bufferSize: 2              # Anzahl Ready-Server im Fleet über den vergebenen hinaus
  minReplicas: 0             # optional, so viele Server hält der Fleet mindestens (vorab gestartet, siehe 6.2)
  defaultTTLSeconds: 7200
  maxTTLSeconds: 21600
  cpuClass: fast             # optional, zusätzlicher nodeSelector spawnpoint.sxcs.de/cpu-class (siehe Abschnitt 10)
  resources:                 # Guaranteed QoS, ganze CPUs
    cpu: "2"
    memory: 4Gi
  configBundleURL: ""        # optional, an CS2\_CFG\_URL
  env:                       # zusätzliche Env für das CS2-Image
    CS2\_SERVER\_HIBERNATE: "0"
  steamToken: required       # optional, required | disabled (GSLT aus dem Token-Pool, siehe 6.5 und 9)
status:
  activeBuild: cs2-12345678  # Name des GameBuild
  fleetRef: cs2-competitive
  readyReplicas: 2
  allocatedReplicas: 1
  observedGeneration: 1
  conditions: \[]          # Ready, BuildSelected, PoolExhausted (siehe 6.2)
```

Validierung (OpenAPI und CEL im CRD):

* Name höchstens 63 Zeichen, weil er als Fleet-Name und als Label-Wert (`agones.dev/fleet`, `spawnpoint.sxcs.de/template`) dient.
* `game`: Enum, derzeit nur `cs2`.
* `buildPolicy`: `auto` oder `manual`, Default `auto`.
* `promotedBuild`: optional, Name eines GameBuild (DNS-Subdomain). `POST /v1/builds/{name}/promote` setzt es. Bei `buildPolicy: manual` wechselt der Template-Reconciler `status.activeBuild` darauf, bei `auto` wird es ignoriert.
* `bufferSize`: 0 bis 100, Default 2.
* `minReplicas`: optional, 0 bis 100, Default 0. Größer als 0 nur mit `bufferSize > 0` und `minReplicas >= bufferSize` (Agones verlangt es für den FleetAutoscaler, die CEL-Regel weist es vorher ab).
* `defaultTTLSeconds` (Default 7200) und `maxTTLSeconds` (Default 21600): je 60 bis 604800 (7 Tage), `defaultTTLSeconds <= maxTTLSeconds`.
* `cpuClass`: optional, gültiger Label-Wert.
* `resources`: Pflicht. `cpu` muss eine positive ganze Zahl von CPUs sein (`2`, `2000m`, nicht `1500m`), `memory` positiv.
* `configBundleURL`: leer oder absolute `http`/`https`-URL, höchstens 2048 Zeichen.
* `env`: höchstens 64 Einträge, Schlüssel sind Env-Namen (`[A-Za-z_][A-Za-z0-9_]*`, höchstens 128 Zeichen), Werte höchstens 4096 Zeichen. Vom Controller verwaltete Variablen (`SRCDS\_TOKEN`, `CS2\_RCONPW`, `CS2\_CFG\_URL`, `CS2\_SKIP\_UPDATE`) sind verboten.
* `steamToken`: optional, `required` oder `disabled` (M8). `required`: Jeder Server holt vor dem Start ein GSLT aus dem Token-Pool und startet ohne Token nicht (Abschnitt 9). `disabled`: kein `token-claim`, der Server startet ohne GSLT (LAN-Betrieb, Steam-Ausfall, Abschnitt 19). Ohne Wert gilt das Controller-Flag `--steam-token` (Default `required`; auf kind/dev `disabled`, außer die Fake-Steam-API ist konfiguriert).
* Das CS2-Image steht nicht im Template, es ist Controller-Konfiguration (gepinnt, siehe Abschnitt 9).

Aktiver Build (`status.activeBuild`, M5):

* Kandidaten sind die `GameBuild`s im Namespace des Templates mit `spec.game` gleich `spec.game` des Templates, `status.phase: Verified` und ohne `deletionTimestamp`.
* `buildPolicy: auto`: der Kandidat mit der numerisch größten `spec.buildId` (Steam-Build-IDs steigen monoton; verglichen als Zahl, nicht als Text), bei Gleichstand der lexikografisch größere Name. Der Branch spielt keine Rolle; Builds anderer Branches gehören deshalb zu Templates mit `manual`.
* `buildPolicy: manual`: `spec.promotedBuild`, sobald dieser Build ein Kandidat ist. Ist er es nicht (fehlt, anderes Spiel, noch nicht oder nie `Verified`), bleibt `status.activeBuild` unverändert. Ohne `promotedBuild` und ohne bisherigen aktiven Build gibt es keinen aktiven Build, auch wenn `Verified`-Builds existieren.
* Ein bereits gesetzter aktiver Build bleibt auch dann aktiv, wenn er später nicht mehr Kandidat ist (z. B. gelöscht), solange die Policy keinen anderen liefert. Laufende Server hängen nur am Snapshot, nicht am GameBuild-Objekt.
* Condition `BuildSelected`: `True` (Reason `NewestVerified` bzw. `Promoted`), wenn der aktive Build der ist, den die Policy verlangt. Sonst `False` mit `NoVerifiedBuild`, `NoPromotedBuild` oder `PromotedBuildNotVerified` (die Meldung nennt den weiter aktiven Build).
* Ohne aktiven Build legt der Reconciler keinen Fleet an (ein vorhandener bleibt unverändert), Condition `Ready=False` mit Reason `NoActiveBuild`.

### 5.2 ServerLease

Ein Lease steht für einen Server, der einem Verbraucher (z. B. einem Match) für begrenzte Zeit zugeordnet ist.

```yaml
apiVersion: spawnpoint.sxcs.de/v1alpha1
kind: ServerLease
metadata:
  name: lease-d74377905d39a64b   # aus Hash des Idempotency-Keys
  labels:
    spawnpoint.sxcs.de/template: cs2-competitive
spec:
  templateRef: cs2-competitive
  idempotencyKey: "konventix-match-4711"
  ttlSeconds: 7200
  allocationDeadlineSeconds: 300  # danach Failed, wenn kein Server frei
  labels:                         # frei, werden an den GameServer übernommen
    konventix.match-id: "4711"
status:
  phase: Ready                    # Pending | Allocating | Ready | Released | Expired | Failed
  gameServerName: cs2-competitive-abcde-xyz12
  build: cs2-12345678
  endpoint:                       # aus der Server-Service-IP (MetalLB), siehe 6.2
    host: 10.99.142.111
    port: 27015
    tvPort: 27020
  credentialsRef: lease-d74377905d39a64b-credentials   # Secret
  allocatedAt: "2026-10-04T18:00:00Z"
  expiresAt: "2026-10-04T20:00:00Z"
  finishedAt: ""                 # Eintritt in Released/Expired/Failed, Basis der Aufbewahrung (6.1)
  notifiedPhase: Ready           # zuletzt zugestellte (2xx) oder aufgegebene Webhook-Phase (6.1)
  observedGeneration: 1
  conditions: \[]                # Allocated, Ready
```

Name: `lease-` plus die ersten 8 Byte des SHA-256 des Idempotency-Keys als Hex (16 Zeichen). Die Funktion `LeaseNameForIdempotencyKey` im API-Paket ist der gemeinsame Vertrag von REST-API und Controller. Die Annotation `spawnpoint.sxcs.de/request-hash` (Konstante `RequestHashAnnotation`) hält den Hash des normalisierten REST-Requests für den Abgleich bei Wiederholungen (siehe 7).

Validierung (OpenAPI und CEL im CRD):

* Name höchstens 63 Zeichen, weil er als Label-Wert `spawnpoint.sxcs.de/lease` am GameServer steht. Dass der Name zum Idempotency-Key passt, prüft die REST-API, CEL kann kein SHA-256.
* `templateRef`: Pflicht, DNS-Label (höchstens 63 Zeichen), unveränderlich.
* `idempotencyKey`: Pflicht, 1 bis 255 druckbare ASCII-Zeichen, unveränderlich.
* `ttlSeconds`: Pflicht, 60 bis 604800, zählt ab `status.allocatedAt`. Renew darf sie nur erhöhen, nie verkürzen (CEL `self >= oldSelf`). Fehlt die TTL im REST-Request, setzt die API `defaultTTLSeconds` des Templates ein. Die Obergrenze `maxTTLSeconds` des Templates prüfen REST-API und Reconciler, weil CEL keine anderen Objekte lesen kann.
* `allocationDeadlineSeconds`: 10 bis 3600, Default 300.
* `labels`: höchstens 32 Einträge, Schlüssel und Werte gültige Kubernetes-Label-Schlüssel und -Werte. Schlüssel mit den Präfixen `spawnpoint.sxcs.de`, `agones.dev`, `kubernetes.io` und `k8s.io` (auch Subdomains) sind reserviert. Unveränderlich, weil sie nur bei der Allokation übernommen werden.

Phasen:

```
Pending -> Allocating -> Ready -> Released
                     \\          \\-> Expired
                      \\-> Failed
```

Zusätzlich (M6): `Pending`, `Allocating` und `Ready` gehen beim Löschen nach `Released`; `Pending` geht ohne Template oder bei `ttlSeconds > maxTTLSeconds` direkt nach `Failed`; `Ready` geht nach `Failed`, wenn der GameServer verloren geht (siehe 6.1). `Released`, `Expired` und `Failed` sind Endzustände.

Umsetzung (M6):

* **Finalizer** `spawnpoint.sxcs.de/lease-cleanup`.
* **GameServer-Markierung:** Die Allokation setzt per `metadata`-Patch der `GameServerAllocation` das Label `spawnpoint.sxcs.de/lease: <lease>` und die Annotation `spawnpoint.sxcs.de/lease-uid: <metadata.uid>` sowie `spec.labels`. Ein GameServer gehört zum Lease, wenn das Label passt, er nicht gelöscht wird und die UID-Annotation passt (oder fehlt). So übernimmt ein neues Lease mit wiederverwendetem Namen nie den GameServer eines freigegebenen Vorgängers.
* **Credentials-Secret** `<lease>-credentials` (`immutable: true`, Typ `Opaque`, OwnerReference (Controller) auf das Lease, Label `spawnpoint.sxcs.de/lease`). Schlüssel `rconPassword` (aus dem Secret `<gameserver>-rcon` des GameServers, Abschnitte 7 und 9) und `serverPassword` (vorerst leer). Ein gleichnamiges fremdes Secret wird nie überschrieben (Condition `Ready=False`, Reason `CredentialsConflict`).
* **Endpoint:** `host` aus der Annotation `spawnpoint.sxcs.de/public-address` des GameServers, `port` 27015, `tvPort` 27020 (dieselben Konstanten wie der Template-Reconciler). `status.build` aus dem Label `spawnpoint.sxcs.de/gamebuild` des GameServers.
* **Endzustände** (`Released`, `Expired`, `Failed`): `credentialsRef` wird geleert (das Secret ist weg), `gameServerName`, `build`, `endpoint`, `allocatedAt` und `expiresAt` bleiben zur Nachverfolgung (wie im API-Vertrag), `finishedAt` hält den Eintritt in den Endzustand.
* **Conditions:** `Allocated` (`True`/`Allocated`; `False` mit `Pending`, `NoCapacity`, `Contention`, `GameServerLost`, `Released`, `Expired`, `TemplateNotFound`, `TTLExceedsMax`), `Ready` (`True`/`LeaseReady`; `False` mit `Pending`, `Allocating`, `WaitingForServer`, `CredentialsConflict`, `ServerNotReady`, `GameServerLost`, `Expired`, `Released`, `NoCapacity`, `TemplateNotFound`, `TTLExceedsMax`). Die Reasons stehen in `internal/controller/serverlease_controller.go`.
* **Kubernetes-Events** am Lease (ohne Credentials): `LeaseReady`, `LeaseRenewed` (neues `expiresAt`), `LeaseExpired`, `LeaseReleased`, `LeaseFailed` und `TTLCapped` (beide `Warning`).

### 5.3 GameBuild

Ein Build pro Steam-Build-ID. Entsteht durch den Versionswächter oder manuell.

```yaml
apiVersion: spawnpoint.sxcs.de/v1alpha1
kind: GameBuild
metadata:
  name: cs2-12345678
spec:
  game: cs2
  steamAppId: 730
  branch: public
  buildId: "12345678"
status:
  phase: Verified        # Pending | Downloading | Snapshotting | Verifying | Verified | Failed
  snapshotName: cs2-12345678
  jobName: cs2-12345678-build   # Build-Job (steamcmd)
  reportedVersion: "1.40.2.1"  # Versionsnummer aus RCON "version" (Zeile "Exe version") im Verifikationslauf
  startedAt: ""
  finishedAt: ""
  notifiedPhase: Verified  # Phase, deren Webhook zugestellt oder aufgegeben ist (M7)
  observedGeneration: 1
  conditions: \[]       # Downloaded, SnapshotReady, Verified, UpToDate (Versionsprüfung, 6.4)
```

`notifiedPhase` (M7) funktioniert wie beim Lease (6.1): Der Build-Controller sendet `build.verified` bzw. `build.failed` (Abschnitt 7), sobald `phase` `Verified` oder `Failed` ist und von `notifiedPhase` abweicht, und trägt die Phase nach einer 2xx-Antwort oder nach dem Aufgeben (`--webhook-give-up`) ein. Ohne `--webhook-url` bleibt das Feld leer. Ein GameBuild hat keinen Finalizer; sein Löschen wartet nicht auf den Webhook.

Validierung: `game` ist ein Enum (derzeit nur `cs2`), `steamAppId` ist positiv (cs2 = 730), `branch` hat den Default `public` und ist ein einfacher Bezeichner (`^[A-Za-z0-9][A-Za-z0-9._-]*$`, höchstens 63 Zeichen), `buildId` besteht nur aus Ziffern (1 bis 20 Zeichen). Ein Build ist genau ein Steam-Build, deshalb ist die gesamte `spec` unveränderlich (CEL `self == oldSelf`). Für einen anderen Build wird ein neues `GameBuild` angelegt. Der Objektname ist `<game>-<buildid>`.

Kind-Ressourcen: Build-Job `<name>-build` (Namen über 57 Zeichen werden gekürzt und mit einem Hash ergänzt, damit der Job-Name als Label-Wert höchstens 63 Zeichen hat), VolumeSnapshot `<name>`, während der Verifikation Test-Pod `<name>-verify` und Secret `<name>-verify` (RCON-Passwort; gleiche Kürzungsregel). Alle tragen das Label `spawnpoint.sxcs.de/gamebuild: <name>`, Test-Pod und Secret zusätzlich `app.kubernetes.io/component: gamebuild-verify`. Job, Test-Pod und Secret haben eine OwnerReference auf das GameBuild, der Snapshot nicht (Abschnitt 6.3). Die ConfigMap `spawnpoint-cs2-entry` (Abschnitt 9) gehört keinem GameBuild.

`reportedVersion` ist die Versionsnummer aus der Zeile `Exe version …` der RCON-Antwort auf `version` (Rückfall: erste gepunktete Zahl hinter dem Wort „version“). Die ersten Zeilen der Antwort stehen in der Meldung der Condition `Verified`.

Condition-Reasons (Auswahl): `Downloaded` mit `WaitingForGoldenPVC`, `GoldenPVCMissing`, `JobRunning`, `JobSucceeded`, `JobFailed`, `BuildIDMismatch`; `SnapshotReady` mit `WaitingForBuildPod`, `SnapshotPending`, `SnapshotReadyToUse`, `SnapshotFailed`, `SnapshotTimeout`, `SnapshotConflict`; `Verified` mit `VerificationPending`, `VerificationRunning`, `TestPodConflict` (jeweils `Unknown`), `VerificationSucceeded` (`True`), `VerificationFailed`, `ServerExited`, `VerificationTimeout`, `SnapshotMissing` (jeweils `False`); `UpToDate` mit `SteamUpToDate` (`True`) und `SteamRequiresNewer` (`False`, Meldung „Steam requires version 1.41.8.9, this build reports 1.41.8.8“), nur an aktiven Builds von Templates (Abschnitt 6.4).

### 5.4 SteamServerAccount

Ein Steam-Game-Server-Account mit GSLT. Spawnpoint erzeugt und verwaltet diese Accounts selbst über die Steam Web API.

```yaml
apiVersion: spawnpoint.sxcs.de/v1alpha1
kind: SteamServerAccount
metadata:
  name: gslt-730-0007
  labels:
    spawnpoint.sxcs.de/app-id: "730"
spec:
  appId: 730
  memo: spawnpoint/gslt-730-0007
status:
  phase: Assigned          # Free | Assigned | Expired | Failed
  steamId: "<steamid>"
  tokenSecretRef: gslt-730-0007-token
  assignedTo: cs2-competitive-abcde-xyz12   # GameServer-Name
  assignedAt: ""
  lastCheckedAt: ""
  observedGeneration: 1
  conditions: \[]         # TokenReady, Synced
```

Validierung: `appId` ist positiv und unveränderlich, `memo` ist Pflicht, unveränderlich und höchstens 128 Zeichen lang. `tokenSecretRef` enthält nur den Secret-Namen (gleicher Namespace). Printer-Columns: App, Phase, Assigned To, Alter, damit `kubectl get ssa` den Pool auf einen Blick zeigt.

Das Token selbst steht nur im referenzierten Secret, nie im Status und in keinem anderen Feld des CRDs.

Umsetzung (M8):

* **Name** `gslt-<appId>-<NNNN>` (kleinste freie vierstellige Nummer), Label `spawnpoint.sxcs.de/app-id`. Der Controller legt die CRs selbst an; von Hand angelegte CRs übernimmt er genauso.
* **Memo** `spawnpoint/<namespace>/<name>` (abweichend vom Beispiel oben mit Namespace): Mehrere Installationen mit demselben Steam-Key (`cs2`, `cs2-dev`) erkennen so nur ihre eigenen Accounts und löschen nie die der anderen.
* **Secret** `<name>-token` (Typ `Opaque`, Schlüssel `token`, OwnerReference auf das CR, Label `spawnpoint.sxcs.de/steam-account`). `status.tokenSecretRef` nennt es.
* **Phase:** leer, solange der Steam-Account noch nicht angelegt ist; `Free` (frei, Token gültig), `Assigned` (`assignedTo` gesetzt), `Expired` (frei, Steam meldet das Token abgelaufen, Reset ausstehend), `Failed` (Steam kennt den Account nicht mehr oder er ist gelöscht).
* **Conditions:** `TokenReady` (`True`/`TokenValid`; `False` mit `TokenExpired`, `SteamAccountMissing`, `SteamError`; fehlt, solange der Steam-Account nicht angelegt ist), `Synced` (`True`/`InSync` nach erfolgreichem Abgleich mit `GetAccountList`; `False`/`SteamAccountMissing`), `Surplus` (`True`, solange der Account über der Zielgröße liegt; seit `lastTransitionTime` läuft die Wartezeit zum Schrumpfen, siehe 6.5).
* **Finalizer** `spawnpoint.sxcs.de/steam-account`: löscht beim Löschen des CRs den Steam-Account (`DeleteAccount`). Ist das CR noch einem existierenden GameServer zugewiesen, wartet der Finalizer, bis der GameServer weg ist.
* Printer-Columns zusätzlich `Steam ID` (priority 1).

## 6\. Controller-Verhalten

### 6.1 Lease-Reconciler

1. Neues Lease: Finalizer setzen, Phase `Pending`.
2. `Allocating`: `GameServerAllocation` gegen den Fleet des Templates (Selector auf `agones.dev/fleet`, `gameServerState: Ready`), dabei Labels setzen: `spawnpoint.sxcs.de/lease=<lease>` plus `spec.labels`.
3. Erfolg: Endpoint aus der Service-IP des GameServers übernehmen (nicht aus `status.address`, siehe 6.2), Credentials-Secret für das Lease anlegen (Inhalt aus den Server-Credentials, siehe Abschnitt 9), `expiresAt` setzen, Phase `Ready`, Event `lease.ready`.
4. Kein Server frei: mit Backoff erneut versuchen, bis `allocationDeadlineSeconds` erreicht ist, dann `Failed`, Event `lease.failed`.
5. TTL: `RequeueAfter` bis `expiresAt`. Bei Ablauf GameServer löschen, Phase `Expired`, Event `lease.expired`.
6. Löschen des Leases (Release): Finalizer löscht den GameServer und das Credentials-Secret, Phase `Released`, Event `lease.released`.
7. Renew: API patcht `spec.ttlSeconds` (begrenzt durch `maxTTLSeconds`), Reconciler berechnet `expiresAt` neu.

Invarianten:

* Ein Lease ist mit höchstens einem GameServer verknüpft. Vor einer neuen Allokation prüfen, ob bereits ein GameServer mit dem Lease-Label existiert (Controller-Neustart mitten in der Allokation).
* Zustand nur im CR-Status, nie im Speicher.
* Status-Updates über die Status-Subresource, mit Konfliktbehandlung (Patch oder Retry).
* Webhook-Zustellung über den Status: `status.notifiedPhase` hält die zuletzt erfolgreich gemeldete Phase. Weicht sie von `status.phase` ab, sendet der Reconciler das Event erneut (mit Backoff), bis Konventix mit 2xx bestätigt. Es gibt keine eigene Outbox.

Umsetzung (M6, Namen und Reasons siehe 5.2):

* **Ein Durchlauf, mehrere Schritte:** Der Reconciler führt ein Lease innerhalb eines Durchlaufs so weit wie möglich (`Pending` → `Allocating` → `Ready`) und schreibt den Status einmal am Ende (Status-Subresource, Merge-Patch mit `resourceVersion`; bei Konflikt neuer Durchlauf nach 1 s). Aktionen (Allokation, Secret, Löschen) sind so gebaut, dass ein Durchlauf nach verlorenem Status-Update sie erkennt statt wiederholt.
* **Pending:** Template per Name lesen (bei NotFound im Cache zur Sicherheit direkt von der API). Fehlt es: `Failed` (`TemplateNotFound`). `spec.ttlSeconds > maxTTLSeconds`: `Failed` (`TTLExceedsMax`). Sonst `Allocating`.
* **Allocating:** Zuerst **live von der API** (nicht aus dem Cache) die GameServer mit dem Lease-Label lesen. Gehört einer zum Lease (5.2), wird er übernommen, ohne neue Allokation. Das schließt die Doppelvergabe aus, auch wenn nach erfolgreicher Allokation das Status-Update scheitert oder der Controller abstürzt: Agones setzt die Labels der `GameServerAllocation` atomar mit dem Wechsel nach `Allocated`. Sonst `GameServerAllocation` (`allocation.agones.dev/v1` über die Kubernetes-API) mit `selectors: [{matchLabels: {agones.dev/fleet: <status.fleetRef des Templates, Rückfall Template-Name>}, gameServerState: Ready}]`, `scheduling: Packed`. Ergebnis `UnAllocated` (Reason `NoCapacity`) oder `Contention` (bzw. API-Fehler 429/503/Timeout, Reason `Contention`): erneuter Versuch per `RequeueAfter`. Die Wartezeit wächst ohne Zustand im Speicher mit der Zeit seit dem Anlegen (ein Viertel davon, 1 s bis 15 s) und endet spätestens an der Frist. Zusätzlich löst jeder GameServer, der im Fleet eines Templates `Ready` wird, die `Allocating`-Leases dieses Templates aus. Frist: `metadata.creationTimestamp + allocationDeadlineSeconds`, danach `Failed` (`NoCapacity`). Ein vorhandener GameServer wird auch nach der Frist noch übernommen.
* **Allokiert, aber Server noch ohne Daten:** Fehlt am GameServer die Annotation `spawnpoint.sxcs.de/public-address` oder das RCON-Secret `<gameserver>-rcon` (direkt von der API gelesen, nur gültig mit Controller-OwnerReference auf genau diesen GameServer; sollte nicht vorkommen, der Sidecar sorgt vor `Ready` für beides), wartet der Reconciler mit `Ready=False` (`WaitingForServer`) und `RequeueAfter` 2 s höchstens 60 s ab `allocatedAt`, dann GameServer löschen und `Failed` (`ServerNotReady`).
* **Ready:** `allocatedAt` ist der Zeitpunkt, zu dem der Reconciler den GameServer zuerst gesehen hat (sekundengenau). `expiresAt = allocatedAt + min(spec.ttlSeconds, maxTTLSeconds)`. Event `LeaseReady`, Metrik `spawnpoint_allocation_duration_seconds` (von `creationTimestamp` bis `Ready`). Ein fehlendes Credentials-Secret wird bei jedem Durchlauf in `Ready` neu angelegt.
* **Renew per kubectl:** Steigt `spec.ttlSeconds`, berechnet der Reconciler `expiresAt` neu (Event `LeaseRenewed`) und plant den Ablauf um. Liegt der Wert über `maxTTLSeconds` des Templates (die REST-API lehnt das mit 422 ab, `kubectl` nicht), kappt der Reconciler `expiresAt` auf `allocatedAt + maxTTLSeconds` und meldet `TTLCapped` (Event, Meldung der Condition `Ready`). Ohne Template gibt es keine Kappung.
* **Ablauf:** `RequeueAfter` bis `expiresAt`. Danach GameServer und Secret löschen, `Expired`, Event `LeaseExpired`. Der Fleet ersetzt den GameServer durch einen frischen.
* **GameServer verloren** (in `Ready` gelöscht, im Löschen, oder Zustand `Unhealthy`, `Shutdown` oder `Error`, z. B. Node-Ausfall oder Handlöschung): GameServer (falls noch da) und Secret löschen, `Failed` (`GameServerLost`), Event `LeaseFailed`. Kein automatischer Ersatz: Der Verbraucher hat sich mit genau diesem Server verbunden und muss neu anfordern. Vor der Entscheidung bestätigt ein Lesen direkt von der API, dass der GameServer wirklich fehlt.
* **Release (Löschen des Leases):** Der Finalizer setzt aus `Pending`, `Allocating` oder `Ready` zuerst den Status `Released` (Event `LeaseReleased`), löscht dann alle GameServer des Leases (Live-Liste über das Label, damit auch einer aus einer nicht protokollierten Allokation erfasst wird) und das Secret und entfernt den Finalizer. Er wartet nicht, bis der GameServer ganz verschwunden ist (Agones räumt den Pod ab, der Fleet legt einen frischen Klon an). `Released` ist deshalb nur kurz sichtbar (vom Status-Update bis zum Entfernen des Finalizers im selben Durchlauf), passend zu 7 („kurz noch die alte Phase, dann `Released`, nach dem Aufräumen 404“). Aus `Expired` oder `Failed` nur aufräumen, ohne Statuswechsel und ohne Event. Mit Webhooks hält der Finalizer das Lease zurück, bis das Event der Endphase zugestellt oder aufgegeben ist (M7, siehe unten).
* **Endzustände** (`Expired`, `Failed`) ändern sich nicht mehr. Beim Eintritt in `Released`, `Expired` oder `Failed` setzt der Reconciler `status.finishedAt`.
* **Aufbewahrung beendeter Leases** (05.10.2026): Leases in `Expired` oder `Failed` löscht der Reconciler selbst, sobald `--lease-retention` (Default `72h`, `0` schaltet das Löschen ab) seit `status.finishedAt` vergangen ist; bis dahin `RequeueAfter` bis zu diesem Zeitpunkt. Das Löschen läuft wie ein DELETE über den Finalizer (nur aufräumen, kein Event außer dem Log). Fehlt `finishedAt` an einem alten Endzustand, setzt der Reconciler es einmalig auf den aktuellen Zeitpunkt. `Released` braucht keine Aufbewahrung: Ein Lease ist nur während seines Löschens `Released` und verschwindet mit dem Entfernen des Finalizers. Ohne Ablauf der Frist ist der Durchlauf in einem Endzustand ein No-op. Mit Webhooks wartet das Löschen zusätzlich auf die Zustellung (oder das Aufgeben) der Endphase (M7).
* **Watches:** ServerLeases, GameServer mit Label `spawnpoint.sxcs.de/lease` (Zustandswechsel des eigenen Servers) und GameServer, die im Fleet eines Templates `Ready` werden (wecken wartende Leases). Secrets werden nicht beobachtet; der Controller liest sie direkt von der API und braucht dafür nur `get`, `create` und `delete`.
* **RBAC:** `serverleases` get/list/watch/update/delete, `serverleases/status` patch, `serverleases/finalizers` update, `servertemplates` get, `gameservers` get/list/watch/delete, `gameserverallocations` create, `secrets` get/create/delete, `events` create/patch.
* **Metriken:** `spawnpoint_leases{phase,template}` (Gauge, beim Abruf aus dem Cache gezählt, kein Zustand im Speicher; Leases ohne Phase zählen als `Pending`) und `spawnpoint_allocation_duration_seconds{template}` (Histogramm, Buckets 1 s bis 600 s).
* **Webhooks (M7):** Die Zustellung macht nur die Rolle `controller` (ein Leader), nicht die API. Gemeinsames Paket `internal/notify` für Lease- und Build-Reconciler (und die SSE-Ableitung der API, Abschnitt 7).
  * Weicht `status.phase` von `status.notifiedPhase` ab und hat die Phase ein Event (`Ready`, `Failed`, `Expired`, `Released`), sendet der Reconciler am Ende des Durchlaufs (nach dem Status-Update) das Event der **aktuellen** Phase: `POST` an `--webhook-url`, Body genau wie im Vertrag, Header `X-Spawnpoint-Event-Id` und `X-Spawnpoint-Signature: sha256=<hex HMAC-SHA256 des Bodys>`, Timeout 10 s. 2xx: `notifiedPhase` per Status-Patch auf die Phase.
  * `occurredAt` ist der Zeitpunkt des Phasenwechsels aus dem Status: `allocatedAt` für `Ready` (der Reconciler setzt `Ready` im Durchlauf, der den GameServer zuerst sieht), `finishedAt` für die Endphasen. Wiederholungen sind dadurch bytegleich.
  * **Backoff ohne Zustand im Speicher:** `RequeueAfter` gleich der Zeit seit dem Phasenwechsel (mindestens 1 s, höchstens 5 min), die Abstände verdoppeln sich also. Keine Queue im Speicher; andere Auslöser (Watch) können einen Versuch vorziehen.
  * **Aufgeben:** Scheitert ein Versuch, nachdem `--webhook-give-up` (Default `1h`) seit dem Phasenwechsel vergangen ist, gibt der Reconciler das Event auf: `notifiedPhase` wird trotzdem gesetzt (das Feld heißt damit „Zustellung der Phase abgeschlossen“), Kubernetes-Event `WebhookGaveUp` (Warning) und Metrik `spawnpoint_webhook_failures_total{kind,result="gave_up"}`; jeder gescheiterte Versuch zählt als `result="retry"`. Konventix gleicht danach per `GET /v1/leases` ab.
  * **Finalizer:** Nach `Released` (Status) und dem Aufräumen von GameServer und Secret bleibt der Finalizer, bis `notifiedPhase` der Endphase entspricht (zugestellt oder aufgegeben). `GET` zeigt so lange `Released`, ein `POST` mit demselben Key 409 (`lease-releasing`). Das Aufräumen selbst wartet nie auf den Webhook.
  * **Aufbewahrung:** Das Löschen nach `--lease-retention` wartet ebenso, bis die Endphase zugestellt oder aufgegeben ist.
  * Ohne `--webhook-url` sind Webhooks aus; dann wird `notifiedPhase` nicht gesetzt und weder Finalizer noch Aufbewahrung warten.
  * Weil ein Versuch bis zu 10 s blockieren kann, laufen bis zu 4 Lease-Reconciles parallel (`MaxConcurrentReconciles`; dasselbe Lease nie zweimal gleichzeitig).
  * Flags der Rolle `controller`: `--webhook-url`, `--webhook-secret-file` (Datei mit dem HMAC-Secret; ohne Datei `$SPAWNPOINT_WEBHOOK_SECRET`; Pflicht, sobald eine URL gesetzt ist), `--webhook-give-up` (Default `1h`).
* **Allokator als Schnittstelle:** Die echte Umsetzung legt `GameServerAllocation`s an. envtest hat den Agones-Aggregated-API-Server nicht; die Tests nutzen einen Fake, der wie Agones einen `Ready`-GameServer des Fleets markiert. `make kind-lease-smoke` prüft die echte Allokation.

### 6.2 Template-Reconciler

* Erzeugt und aktualisiert den `Fleet` zum Template (OwnerReference auf das Template).
* Fleet-Strategie `RollingUpdate`. `Allocated`-GameServer werden von Agones nicht ersetzt.
* Setzt im Pod-Template das Volume für die Spieldateien als generic ephemeral volume mit `dataSource` auf den `VolumeSnapshot` des aktiven Builds (siehe Abschnitt 8, offen bis Meilenstein 1 bestätigt).
* `buildPolicy: auto`: Wechselt `status.activeBuild` auf den neuesten `Verified`-Build und patcht den Fleet.
* `buildPolicy: manual`: Wechsel erst nach `POST /v1/builds/{name}/promote`.
* Netzwerk: keine `hostPort`s (`ports: []` im GameServer-Spec). Jeder GameServer bekommt einen eigenen `Service` vom Typ `LoadBalancer` aus dem MetalLB-Pool `gameserver` (Annotation `metallb.io/address-pool: gameserver`, `externalTrafficPolicy: Local`, Selector `agones.dev/gameserver=<name>`). Ports immer fest: `27015/UDP` (Game), `27015/TCP` (RCON), `27020/UDP` (CSTV). Die Service-IP geht per `+net_public_adr` an CS2 und als Annotation an den GameServer (`spawnpoint.sxcs.de/public-address` vom Controller, nach dem Start `agones.dev/sdk-public-address` vom Sidecar, siehe unten und Abschnitt 9).
* Die Services legt der Controller an (Watch auf GameServer des Fleets, OwnerReference auf den GameServer), nicht der Pod selbst. Damit braucht der Pod kein RBAC auf Services. Der Prototyp nutzt dafür noch einen initContainer mit `kubectl`.
* Die Poolgröße (derzeit 41 Adressen, 10.99.142.110–150) begrenzt die Zahl gleichzeitiger Server. Bleibt ein Service ohne IP, setzt der Template-Reconciler eine Condition `PoolExhausted`.
* `status.address` des GameServers ist die Node-IP und für Spieler unbrauchbar. Maßgeblich ist die Service-IP.
* Setzt `nodeSelector` `sxcs.de/workload: gameserver` und die passende Toleration (Taint `sxcs.de/workload=gameserver:NoSchedule`), zusätzlich nach `cpuClass`, falls gesetzt. Requests gleich Limits (Guaranteed QoS).

Umsetzung (M5):

* **Fleet** `<template>` im Namespace des Templates, OwnerReference (Controller) auf das Template, Labels `spawnpoint.sxcs.de/template: <template>` und `app.kubernetes.io/{name,managed-by}: spawnpoint`. Strategie `RollingUpdate` (`maxSurge`/`maxUnavailable` 25 %), `scheduling: Packed`, GameServer-Spec: `container: cs2`, `ports: []`, `health` wie im Prototyp (`initialDelaySeconds: 120`, `periodSeconds: 10`, `failureThreshold: 3`), `sdkServer.logLevel: Info`. GameServer und Pod tragen die Labels `spawnpoint.sxcs.de/template` und `spawnpoint.sxcs.de/gamebuild: <aktiver Build>` (der Lease-Reconciler liest daraus `status.build`). Pod-Aufbau siehe Abschnitt 9.
* Der Klon (`cs2-data`) bekommt die StorageClass `--fleet-storage-class` (Default `ceph-rbd`), `dataSource` auf `status.snapshotName` des aktiven Builds und als Größe `status.restoreSize` des Snapshots (Rückfall: Request des Basis-PVC, wie beim Test-Pod). Fehlt der Snapshot, bleibt der Fleet unverändert: `Ready=False`, Reason `SnapshotMissing`.
* **Idempotenz:** Der Reconciler berechnet den Soll-Spec des Fleets ohne `replicas` und legt seinen Hash als Annotation `spawnpoint.sxcs.de/spec-hash` am Fleet ab. Nur wenn der Hash abweicht, ersetzt er `spec` (und übernimmt dabei `spec.replicas` des vorhandenen Fleets, die der Autoscaler pflegt). Defaults des Agones-Webhooks lösen so keine Dauer-Updates aus; Handänderungen am Fleet überschreibt erst die nächste Änderung am Template oder Build. In den Hash geht auch der Inhalt von `entry.sh` ein: Eine neue Fassung rollt die `Ready`-Server aus. Ein fremder Fleet gleichen Namens (ohne OwnerReference auf das Template) wird nie übernommen: `Ready=False`, Reason `FleetConflict`.
* **Puffer:** `bufferSize > 0`: `FleetAutoscaler` `<template>` (OwnerReference auf das Template, gleicher Spec-Hash-Mechanismus) mit Policy `Buffer`, `bufferSize` aus dem Template, `minReplicas` aus dem Template (Default 0) und `maxReplicas = max(--fleet-max-replicas, bufferSize, minReplicas)`, Default 40 (Poolgröße 41 minus eine Reserve). Agones hält damit `max(minReplicas, vergebene + bufferSize)` Server, höchstens `maxReplicas`: Mit `minReplicas: N` und `bufferSize: 1` laufen N Server vorab, und erst wenn alle vergeben sind, kommt jeweils einer dazu (statt immer `bufferSize` freie über den vergebenen, die vor einer Runde mit vielen Matches erst nach dem Vergeben nachstarten). Ein neuer Fleet startet mit `replicas = max(bufferSize, minReplicas)`. `bufferSize: 0`: kein Autoscaler (ein vorhandener wird gelöscht), `replicas: 0`; vergebene Server bleiben bis zur Freigabe.
* **Service pro GameServer:** Der Reconciler beobachtet GameServer mit `agones.dev/fleet: <template>` und legt pro GameServer ohne `deletionTimestamp` einen Service mit dem Namen des GameServers an (Rückfall bei ungültigem DNS-Label: gekürzt mit Hash). Labels `spawnpoint.sxcs.de/template`, `spawnpoint.sxcs.de/gameserver: <gs>`, `app.kubernetes.io/component: gameserver-service`; Annotation `metallb.io/address-pool: <--metallb-address-pool>` (Default `gameserver`); `type: LoadBalancer`, `externalTrafficPolicy: Local`, Selector `agones.dev/gameserver: <gs>`, Ports `game-udp` 27015/UDP, `rcon-tcp` 27015/TCP, `tv-udp` 27020/UDP. OwnerReference auf den GameServer (ohne `blockOwnerDeletion`), Abweichungen in Ports, Selector, Typ oder Pool-Annotation werden zurückgesetzt.
* Hat der Service eine IP (`status.loadBalancer.ingress[0].ip`), schreibt der Reconciler sie als Annotation **`spawnpoint.sxcs.de/public-address`** (nur die IP, Ports sind fest) an den GameServer. Daraus liest sie der Sidecar (Abschnitt 9) und später der Lease-Reconciler.
* **`PoolExhausted`:** `True`, solange mindestens ein Service des Templates länger als `--service-ip-timeout` (Default 60s) nach dem Anlegen keine IP hat; die Meldung nennt Anzahl und die ersten Services. Sonst `False` (Reason `AddressesAssigned`). Bis zum Ablauf der Frist schaut der Reconciler per `RequeueAfter` erneut nach.
* **Status:** `fleetRef`, `readyReplicas` und `allocatedReplicas` aus dem Fleet-Status, `observedGeneration`. `Ready=True` (Reason `FleetUpToDate`), wenn der Fleet zum Template und zum aktiven Build passt; sonst `False` mit `NoActiveBuild`, `SnapshotMissing` oder `FleetConflict`. Kubernetes-Events: `FleetCreated`, `FleetUpdated` (mit altem und neuem Build), `ActiveBuildChanged`.
* Watches: Template, eigene Fleets und FleetAutoscaler, alle GameBuilds (lösen die Templates desselben Spiels aus), GameServer mit Label `agones.dev/fleet`, Services mit Label `spawnpoint.sxcs.de/template`. Kein Finalizer: Fleet und Autoscaler gehen per OwnerReference mit dem Template, Services mit ihrem GameServer.
* Der Reconciler hält wie der Build-Controller die ConfigMap `spawnpoint-cs2-entry` aktuell, bevor er einen Fleet anlegt oder ändert.

Zusätzliche Flags der Rolle `controller` (M5):

|Flag|Default|Zweck|
|-|-|-|
|`--fleet-storage-class`|`ceph-rbd`|StorageClass der Klone im Fleet|
|`--fleet-max-replicas`|`40`|`maxReplicas` des FleetAutoscalers (mindestens `bufferSize` und `minReplicas`)|
|`--metallb-address-pool`|`gameserver`|Wert der Annotation `metallb.io/address-pool` der Services|
|`--service-ip-timeout`|`60s`|Ab hier zählt ein Service ohne IP als `PoolExhausted`|
|`--fleet-fake-server`|aus|Ersetzt `cs2` im Fleet durch das Spawnpoint-Image in der Rolle `fake-cs2` (nur Tests und kind)|

`--cs2-image` und `--spawnpoint-image` (Abschnitt 6.3) gelten auch für den Fleet.

### 6.3 Build-Controller

1. Neues `GameBuild`: Phase `Pending`. Der Build-Job startet erst, wenn das Basis-PVC frei ist (RWO, immer nur ein Build-Job gleichzeitig): kein anderes `GameBuild` in `Downloading` oder `Snapshotting`, kein unbeendeter Build-Job eines anderen Builds und kein älteres `GameBuild` in `Pending` (Reihenfolge: `creationTimestamp`, dann Name). Bis dahin `RequeueAfter`, Condition `Downloaded=False` mit Reason `WaitingForGoldenPVC` und dem blockierenden Build in der Meldung. Fehlt das Basis-PVC: Reason `GoldenPVCMissing`.
2. Phase `Downloading`: Job `<name>-build` mit OwnerReference auf das GameBuild, `backoffLimit: 2`, `activeDeadlineSeconds` aus `--build-job-deadline`, Pod mit uid/gid/fsGroup 1000, ohne ServiceAccount-Token, nodeSelector und Tolerations aus `--build-node-selector` und `--build-tolerations` (Default: beide leer, siehe Platzierung unten) und Resources aus `--build-cpu-request` (500m), `--build-memory-request` (1Gi), `--build-memory-limit` (2Gi) und optional `--build-cpu-limit` (Default: kein CPU-Limit, der Download soll nicht hart gedrosselt werden). Der Container führt `steamcmd +login anonymous +app_update <steamAppId> -beta <branch> validate` auf dem Basis-PVC aus und vergleicht danach `buildid` in `steamapps/appmanifest_<steamAppId>.acf` mit `spec.buildId`. Weicht sie ab (Steam ist inzwischen weiter), endet er mit Exit-Code 3 und einer Termination-Message; eine `podFailurePolicy` lässt den Job dann ohne Wiederholung scheitern. Das GameBuild geht auf `Failed` mit Reason `BuildIDMismatch`, andere Job-Fehler mit `JobFailed`.
   * **Delta-Update mit Rückfall auf Vollinstallation (Fakten in Abschnitt 8):** Steht im vorhandenen `appmanifest_<steamAppId>.acf` ein Fehlerstand eines früheren Laufs (`StateFlags` ≠ 4 oder `UpdateResult` ≠ 0), setzt das Skript ihn auf `4`/`0` zurück, damit steamcmd wieder ein Delta versucht. Scheitert das Delta und enthalten die neuen Zeilen von `Steam/logs/content_log.txt` (`$HOME`, Pfad per `SPAWNPOINT_STEAM_LOG` änderbar) `Access Denied`, **revalidiert** das Skript: `steamapps/downloading` und `steamapps/temp` entfernen, Fehlerstand erneut zurücksetzen, den Block `InstalledDepots` im Manifest leeren (Rest bleibt) und `app_update … validate` erneut ausführen. steamcmd prüft dann die vorhandenen Dateien gegen den neuen Build und lädt nur die abweichenden Chunks. Scheitert auch das mit `Access Denied`, entfernt das Skript Manifest, `steamapps/downloading` und `steamapps/temp` und führt `app_update` als Vollinstallation erneut aus; in jedem anderen Fehlerfall bleibt das Manifest erhalten und der Job scheitert. Die Termination-Message nennt den Pfad (`via DeltaUpdate`/`Revalidate`/`FullInstall`) und die steamcmd-Exit-Codes; die Condition `Downloaded` und das Event `Downloaded` übernehmen den Pfad.
3. Job erfolgreich: `Downloaded=True`, Phase `Snapshotting`. Der Controller löscht die beendeten Pods des Jobs und wartet, bis sie verschwunden sind. Erst dann ist das Volume sicher ausgehängt (der Kubelet gibt das Pod-Objekt erst nach dem Unmount frei). Der Job selbst bleibt als Nachweis stehen. Dann `VolumeSnapshot` `<name>` des Basis-PVC mit der konfigurierten Klasse anlegen, auf `readyToUse` warten (`SnapshotReady=True`, `status.snapshotName`), Phase `Verifying`. `status.error` am Snapshot oder Überschreitung von `--snapshot-timeout`: `Failed`.
4. Phase `Verifying`: Der Controller startet einen Test-Pod `<name>-verify` aus `status.snapshotName`, außerhalb jedes Fleets. Ablauf und Aufbau:
   * Vorher: ConfigMap `spawnpoint-cs2-entry` mit dem gepatchten `entry.sh` sicherstellen (anlegen oder Inhalt aktualisieren, Abschnitt 9) und Secret `<name>-verify` mit einem zufälligen RCON-Passwort anlegen (32 Hex-Zeichen, `immutable`, OwnerReference auf das GameBuild). Das Passwort erscheint nie in Logs, Events oder Status (Regel 10). Existiert das Secret schon, wird es wiederverwendet; das Passwort gilt also pro Verifikationslauf.
   * **Einfacher Pod, kein Agones-GameServer:** `Ready` eines GameServers setzt das Agones-SDK voraus (Sidecar erst in M9), und der Test braucht weder Allokation noch Service. Prüfkriterium ist deshalb nur die RCON-Antwort, nicht `Ready`.
   * Pod: OwnerReference auf das GameBuild, `restartPolicy: Never`, ohne ServiceAccount-Token, uid/gid/fsGroup 1000, nodeSelector und Tolerations aus `--verify-node-selector` und `--verify-tolerations` (Default `sxcs.de/workload=gameserver` und `sxcs.de/workload=gameserver:NoSchedule`, siehe Platzierung unten), Guaranteed QoS. Volume `game`: generic ephemeral volume, StorageClass `--verify-storage-class` (Default `ceph-rbd`), `dataSource` auf den VolumeSnapshot, Größe aus `status.restoreSize` des Snapshots (Rückfall: Request des Basis-PVC), gemountet auf `/home/steam/cs2-dedicated`. Der Klon verschwindet mit dem Pod.
   * Container `cs2`: `--cs2-image` (Default: das gepinnte `joedwards32/cs2`-Image des Build-Jobs), `entry.sh` aus der ConfigMap per `subPath` auf `/home/steam/entry.sh`, Env `CS2_SKIP_UPDATE=1`, `CS2_SERVER_HIBERNATE=0`, `CS2_LAN=1` (LAN-Modus, kein GSLT nötig), `CS2_PORT=27015`, `CS2_RCONPW` aus dem Secret. Requests gleich Limits aus `--verify-cpu`/`--verify-memory` (Default 2 CPU / 4Gi). Keine Ports nach außen, kein Service.
   * Container `verifier`: Spawnpoint-Image (`--spawnpoint-image`) in der Rolle `--role=build-verifier`, Passwort per Env `SPAWNPOINT_RCON_PASSWORD` aus dem Secret (nie als Argument). Er verbindet sich per Source-RCON (TCP, CS2 mit `-usercon`) mit `127.0.0.1:27015`, wiederholt Verbindung und Login alle 2 s bis zu seiner Frist (90 % von `--verify-timeout`), führt `version` aus, schreibt ein kompaktes JSON-Ergebnis (`version`, erste Zeilen `raw`, `error`) als Termination-Message und endet mit 0 (Version erkannt) oder 1. Drei abgelehnte Logins oder eine Antwort ohne erkennbare Versionsnummer beenden ihn sofort mit Fehler. Der Controller braucht damit keinen Netzwerkzugang zu Pods, und der Ablauf ist auf kind derselbe.
   * Der Controller liest den Pod per `APIReader` (kein Pod-Cache, wie in M3) und schaut alle 10 s per `RequeueAfter` nach. Entscheidend ist der Zustand des Containers `verifier`: beendet mit 0 und gültigem Ergebnis → bestanden; sonst `VerificationFailed` mit dem Fehler des Verifiers. Endet `cs2` vorher: `ServerExited` (nur Exit-Code und Reason, nie Logs oder Termination-Message des Spielservers). Pod `Failed` (z. B. Eviction): `VerificationFailed`. Verschwindet der Pod vorher (gelöscht, Node-Drain), startet ein neuer.
   * Zeitbudget: `--verify-timeout` (Default 15m) ab Eintritt in `Verifying`, gemessen an `lastTransitionTime` der Condition `Verified` (bleibt `Unknown`, bis entschieden ist). Danach `Failed` mit `VerificationTimeout` und einer Zusammenfassung des Pod-Zustands (Phase, Unschedulable-Grund, wartende Container).
   * Ein fremder Pod oder ein fremdes Secret mit demselben Namen wird nie übernommen: Reason `TestPodConflict`, bis er weg ist (das Zeitbudget läuft weiter). Fehlt der Snapshot: `SnapshotMissing`.
5. Entscheidung: zuerst den Status setzen (Phase `Verified` mit `reportedVersion`, Condition `Verified=True`, oder `Failed` mit `Verified=False`; jeweils `finishedAt`), Kubernetes-Event `BuildVerified` bzw. `BuildFailed`, dann Test-Pod und Secret löschen. Jeder spätere Reconcile eines beendeten Builds wiederholt das Löschen, falls es scheiterte. Danach sendet der Controller den Webhook `build.verified`/`build.failed` (Abschnitt 7, `status.notifiedPhase` wie in 5.3 und 6.1).

* **Platzierung:** Der Build-Job läuft nie auf dem Gameserver-Node: keine Tolerations und kein nodeSelector, er bekommt Resources (Requests und Memory-Limit, siehe Schritt 2) und konkurriert so nicht mit Matches. Das Golden-PVC ist Ceph RBD und von jedem Node aus attachbar, steamcmd braucht kein AVX. Der Test-Pod dagegen läuft bewusst auf dem Gameserver-Node (`--verify-node-selector`, `--verify-tolerations`), weil CS2 AVX braucht und dort die echten Server laufen. Hintergrund (Vorfall 2026-10-05): Der erste Build-Job (steamcmd, ca. 73 GB) landete ohne Resource-Limits auf `rke2-agent-gs-1` (14 vCPU, einziger Node mit AVX), der Node rebootete zwei Minuten später (Ursache nicht belegt).

Builds ohne Basis-PVC-Bedarf blockieren sich nicht: Während ein Build verifiziert, darf der nächste schon herunterladen. Mehrere Verifikationen können gleichzeitig laufen (je ein Test-Pod).

`startedAt` wird beim Anlegen des Jobs gesetzt, `finishedAt` bei `Verified` oder `Failed`. Kubernetes-Events (nicht die Webhooks aus Abschnitt 7): `BuildJobCreated`, `Downloaded`, `SnapshotCreated`, `SnapshotReady`, `VerificationStarted`, `BuildVerified`, `BuildFailed`.

Snapshot-Besitz: Der VolumeSnapshot bekommt **keine** OwnerReference auf das GameBuild, nur das Label. Das Löschen eines GameBuilds löscht damit nicht den Snapshot, von dem noch Klone laufender Server stammen können (Verhalten von ceph-csi offen, Abschnitt 19). Snapshots löscht die Retention (Abschnitt 8) zusammen mit ihrem GameBuild; den Snapshot eines von Hand gelöschten GameBuilds löscht der Betreiber. Ein neu angelegtes GameBuild gleichen Namens übernimmt einen vorhandenen Snapshot mit passendem Label und Quell-PVC; ein fremder Snapshot gleichen Namens führt zu `Failed` (Reason `SnapshotConflict`). Der Controller setzt keinen Finalizer: Job, Test-Pod (samt Klon) und RCON-Secret räumt die Garbage-Collection über die OwnerReference ab.

Konfiguration (Flags der Rolle `controller`, Defaults für das RKE2-Cluster):

|Flag|Default|Zweck|
|-|-|-|
|`--namespace`|`cs2`|Spiel-Namespace: CRs, Basis-PVC, Jobs, Snapshots und alles Weitere, was der Controller verwaltet. Der Manager cacht nur diesen Namespace. Gleiche Bedeutung in allen Rollen.|
|`--release-namespace`|`$POD_NAMESPACE`, sonst `--namespace`|Namespace, in dem Spawnpoint selbst läuft: Leader-Election-Lease des Controllers (`LeaderElectionNamespace`), für die Rolle `ui` auch Lease und api-Deployment. Leer (lokal gegen kind) gilt `--namespace`.|
|`--golden-pvc`|`cs2-golden`|Basis-PVC|
|`--volume-snapshot-class`|`csi-rbd-snap`|Klasse der Build-Snapshots|
|`--steamcmd-image`|`docker.io/joedwards32/cs2@sha256:f7f5…0cd6`|Image des Build-Jobs (per Digest)|
|`--build-download-script`|leer|Ersetzt den steamcmd-Aufruf (Shell-Snippet), nur für Tests und kind. Die Build-ID-Prüfung läuft immer.|
|`--build-node-selector`|leer|`key=value,…` für den Build-Pod|
|`--build-tolerations`|`sxcs.de/workload=gameserver:NoSchedule`|`key[=value]:Effect,…` für den Build-Pod|
|`--build-job-deadline`|`3h`|`activeDeadlineSeconds` des Jobs|
|`--snapshot-timeout`|`30m`|Höchstdauer bis `readyToUse`|
|`--cs2-image`|wie `--steamcmd-image`|Spielserver-Image des Test-Pods (gepinnt, passend zum eingebetteten `entry.sh`)|
|`--spawnpoint-image`|`$SPAWNPOINT_IMAGE`|Spawnpoint-Image für den Verifier-Container (gepinnt). Das Manager-Deployment setzt die Variable per Kustomize-`replacements` auf sein eigenes Image. Ohne Wert startet der Controller nicht.|
|`--verify-storage-class`|`ceph-rbd`|StorageClass des Klons im Test-Pod|
|`--verify-timeout`|`15m`|Höchstdauer der Verifikation ab Eintritt in `Verifying`|
|`--verify-cpu`, `--verify-memory`|`2`, `4Gi`|Requests = Limits des Containers `cs2` im Test-Pod|
|`--verify-fake-server`|aus|Ersetzt `cs2` durch das Spawnpoint-Image in der Rolle `fake-cs2` (nur Tests und kind)|

Alle Images werden beim Start geprüft: gesetzt und nicht `:latest`.

Weitere Rollen des Spawnpoint-Binaries für den Test-Pod: `--role=build-verifier` (`--rcon-address`, Default `127.0.0.1:27015`; `--rcon-timeout`; `--termination-log`, Default `/dev/termination-log`; Passwort aus `SPAWNPOINT_RCON_PASSWORD`) und `--role=fake-cs2` (`--rcon-listen`, `--install-dir`, `--app-id`): ein minimaler RCON-Server, der die Build-ID aus `steamapps/appmanifest_<appId>.acf` im Klon liest und auf `version` mit `Exe version 1.0.0.<buildid>` antwortet. Damit prüft `make kind-build-smoke` den ganzen Weg `Pending` → `Verified` auf kind, inklusive Klon des richtigen Snapshots.

* Hinweis zur Verifikation: CS2 kennt kein `version` mehr („Unknown command 'version'!“, echter Lauf 05.10.2026); der Verifier fällt dann auf `status` zurück und liest die Zeile `version : 1.41.x.x/…`.

### 6.4 Versionswächter

* CronJob `spawnpoint-version-watcher` alle 5 Minuten (`concurrencyPolicy: Forbid`), Teil des Helm-Charts (`versionWatcher.enabled`, in jedem Release an, auch `cs2-dev`: dort war er bis 07.10.2026 aus, `cs2-dev` blieb nach dem Update auf 1.41.8.9 auf 1.41.8.8 und aktuelle Clients konnten nicht joinen); `config/version-watcher/` bleibt als Kustomize-Variante.
* Ein initContainer mit dem gepinnten `joedwards32/cs2`-Image schreibt die Ausgabe von `steamcmd +login anonymous +app_info_update 1 +app_info_print 730 +quit` in ein `emptyDir`.
* Der Hauptcontainer ist das Spawnpoint-Image in der Rolle `--role=version-watcher` (`--app-info-file`, `--game`, `--app-id`, `--branch`, `--namespace`). Er parst die KeyValues-Ausgabe (`"730"` → `depots` → `branches` → `<branch>` → `buildid`) und legt `GameBuild` `cs2-<buildid>` an. Idempotent über den Namen, `AlreadyExists` gilt als Erfolg. Fehlt Branch oder Build-ID, endet der Lauf mit Fehler und legt nichts an.
* **Herzschlag:** Nach jedem erfolgreichen Lauf (auch wenn das GameBuild schon existiert) schreibt der Wächter Zeit (`lastSuccess`, RFC 3339), `game`, `appId`, `branch` und die gesehene `buildId` in die ConfigMap `spawnpoint-version-watcher` im Spiel-Namespace (keine Credentials). Ein fehlgeschlagener Lauf schreibt nichts. Ein abgeschalteter oder fehlender CronJob (er liegt im Release-Namespace und existiert dann gar nicht) fällt so trotzdem auf: Der Controller meldet `spawnpoint_version_watcher_last_success_timestamp_seconds` (0 ohne ConfigMap), Alert `SpawnpointVersionWatcherStale`, die Status-Oberfläche warnt (13.1).
* Eigenes ServiceAccount; der CronJob läuft im Release-Namespace und legt die `GameBuild`s im Spiel-Namespace an (`--namespace`), seine Role liegt deshalb im Spiel-Namespace: `get` und `create` auf `gamebuilds`, `create` auf `configmaps`, `get` und `update` nur auf die ConfigMap `spawnpoint-version-watcher`.
* Einzige Quelle für neue Builds ist steamcmd `app\_info\_print` (Entscheidung 05.10.2026).
* **Versionsprüfung der ausgelieferten Builds** (Entscheidung 07.10.2026): Der Controller (nur der Leader) fragt alle `--steam-version-check-interval` (Default 10 Minuten, Chart `controller.steamVersionCheck.interval`, `0` schaltet ab, z. B. LAN ohne Internet) für den aktiven Build jedes Templates `ISteamApps/UpToDateCheck/v1?appid=<steamAppId>&version=<reportedVersion>` (ohne Key, Basis `--steam-api-url`) und setzt am GameBuild die Condition `UpToDate` (`True`/`False`, Meldung mit der verlangten Version). Builds ohne `reportedVersion` werden übersprungen, jede Version wird pro Lauf einmal gefragt, unveränderte Antworten schreiben nichts. Ist Steam nicht erreichbar, bricht der Lauf ab, protokolliert das und lässt die Conditions unverändert; `spawnpoint_steam_api_errors_total` zählt das nicht (das bleibt der Token-Pool). Daraus `spawnpoint_template_build_up_to_date{template,build}` und Alert `SpawnpointTemplateBuildOutdated`: Er fängt den eigentlichen Schaden (Clients mit aktueller Version können nicht joinen), auch wenn der Wächter läuft, aber Build oder Rollout hängen.
* Metrik: installierter Build gegenüber aktuellem Build. Der CronJob-Pod lebt zu kurz für einen Scrape; der Controller leitet `spawnpoint_build_latest` aus dem neuesten `GameBuild` ab (Abschnitt 13).

### 6.5 Token-Pool-Reconciler (SteamServerAccount)

* **Poolgröße:** Ziel ist die maximale Zahl gleichzeitiger Server über alle Templates plus eine konfigurierbare Reserve. Fehlt Kapazität, `CreateAccount` (App 730, Memo `spawnpoint/<name>`), Token ins Secret.
* **Claim:** Der interne Endpunkt weist einen `Free`-Account einem GameServer zu (Phase `Assigned`, `assignedTo`). Idempotent über den GameServer-Namen: Ein zweiter Claim desselben GameServers liefert denselben Account. Zuweisung per optimistischer Nebenläufigkeit (`resourceVersion`), bei Konflikt den nächsten freien Account nehmen.
* **Freigabe:** Watch auf GameServer. Wird der zugewiesene GameServer gelöscht, geht der Account zurück auf `Free`. Ein Token darf nie zwei laufenden Servern gleichzeitig zugeordnet sein.
* **Abgleich:** periodisch `GetAccountList`. Abgelaufene Tokens per `ResetLoginToken` erneuern und das Secret aktualisieren. Steam-Accounts mit Spawnpoint-Memo ohne passendes CR per `DeleteAccount` löschen. CRs ohne Steam-Account auf `Failed`.
* **Schrumpfen:** freie Accounts oberhalb der Zielgröße nach einer Wartezeit löschen, nie unter ein Minimum.
* **Valve-Grenzen:** höchstens 1000 Server-Accounts pro Steam-Konto. Ein Token pro gleichzeitig laufendem Server (ein zweiter Server mit demselben Token trennt den ersten). Ein Passwort-Reset des Kontos über den Steam-Support regeneriert alle Tokens, der Abgleich muss das erkennen. Lange ungenutzte Tokens laufen ab.

Umsetzung (M8):

* **Ein Pool-Durchlauf:** Der Reconciler arbeitet nicht pro Account, sondern über den ganzen Pool eines Namespaces (alle Ereignisse landen auf demselben Schlüssel, `MaxConcurrentReconciles` 1). Reihenfolge pro Durchlauf: Freigaben → Abgleich mit Steam (falls fällig) → fehlende Accounts anlegen → Reset abgelaufener Tokens → Zielgröße und `Surplus` → Löschen überzähliger Accounts. Danach `RequeueAfter` bis zum nächsten fälligen Abgleich oder Löschzeitpunkt.
* **Zielgröße** (nur Templates mit wirksamem `steamToken: required`, ohne `deletionTimestamp`): `maxServer(t) = 0` bei `bufferSize: 0`, sonst `max(--fleet-max-replicas, bufferSize, minReplicas)` (wie `maxReplicas` des FleetAutoscalers, 6.2). Weil alle Fleets zusammen durch den MetalLB-Pool (`--fleet-max-replicas`) begrenzt sind, ist der Bedarf `max_t maxServer(t)`, nicht die Summe. `Ziel = clamp(max(Bedarf, zugewiesene Accounts) + --steam-pool-reserve, --steam-pool-min, --steam-pool-max)`; ohne Bedarf und ohne Zuweisungen entfällt die Reserve (dann gilt nur `--steam-pool-min`). Mit den Defaults (40, Reserve 2) sind das 42 Accounts, vorab angelegt (Steam-Ausfall, Abschnitt 19).
* **Wachsen:** Liegen weniger nutzbare Accounts (Phase leer, `Free`, `Assigned`, `Expired`, ohne `deletionTimestamp`) vor als das Ziel, legt der Reconciler CRs an (Name und Memo siehe 5.4). Erst danach `CreateAccount` (App `--steam-app-id`, Memo aus `spec.memo`). Vor jedem `CreateAccount` sucht er in `GetAccountList` einen Account mit genau diesem Memo und übernimmt ihn (Absturz zwischen `CreateAccount` und Status-Update). Token ins Secret, dann Status (`steamId`, `tokenSecretRef`, `Free`).
* **Abgleich:** `GetAccountList`, sobald ein Account noch nie oder vor mehr als `--steam-sync-interval` (Default 10m) geprüft wurde, ein Account angelegt werden muss oder ein Reset fällig ist. Pro Account: fehlt die `steamId` in der Liste oder ist sie `is_deleted` → `Failed` (`SteamAccountMissing`, Event). Weicht `login_token` vom Secret ab (Passwort-Reset regeneriert alle Tokens) → Secret aktualisieren. `is_expired` und frei → `Expired`, dann `ResetLoginToken`, Secret aktualisieren, `Free`. `is_expired` und zugewiesen → kein Reset (der laufende Server hält das Token), `TokenReady=False` (`TokenExpired`), Reset nach der Freigabe. Abweichendes Memo → `SetMemo`. `lastCheckedAt` = Zeitpunkt des Abgleichs. Steam-Accounts mit Memo-Präfix `spawnpoint/<namespace>/`, die nicht gelöscht sind und zu keinem CR gehören (weder per `status.steamId` noch, bei CRs ohne `steamId`, per Memo; CR-Liste direkt von der API, nicht aus dem Cache), löscht er per `DeleteAccount`.
* **Freigabe:** Ist der GameServer aus `assignedTo` nicht mehr da (bestätigt per Lesen direkt von der API, der Cache kann einen gerade angelegten GameServer noch nicht kennen), geht der Account auf `Free` (`assignedTo`, `assignedAt` leer). Watch auf GameServer (Löschungen). Solange der GameServer existiert (auch im Löschen, `Shutdown`, `Error`), bleibt der Account zugewiesen: Ein Token wird nur frei, wenn kein Pod es mehr nutzen kann.
* **Schrumpfen:** Liegen mehr nutzbare Accounts vor als das Ziel, bekommen so viele freie Accounts (zuerst noch nicht angelegte, dann `Expired`, dann `Free`, jeweils mit dem größten Namen zuerst) `Surplus=True`; `Failed`-Accounts ohne Zuweisung sind immer überzählig. Ist `Surplus` länger als `--steam-pool-shrink-delay` (Default 1h) `True`, löscht der Reconciler das CR (Vorbedingung `resourceVersion`, damit ein gleichzeitiger Claim gewinnt), der Finalizer den Steam-Account. Fällt der Account wieder unter das Ziel oder wird er zugewiesen, geht `Surplus` auf `False`. Nie unter `--steam-pool-min`.
* **Fehler:** Steam-Fehler (HTTP 429/5xx, Timeout, leere Antwort) zählen in `spawnpoint_steam_api_errors_total{method}`, setzen `TokenReady=False` (`SteamError`) am betroffenen Account und beenden den Durchlauf mit Fehler: exponentielles Backoff der Workqueue (1 s bis 5 min). Der Client begrenzt selbst auf 1 Anfrage/s (Burst 5) und hält `Retry-After` einer 429-Antwort ein. Ungültiger Key (401/403) ist kein Wiederholungsfall für den Client, der Durchlauf versucht es trotzdem mit Backoff erneut.
* **Steam-Client** (`internal/steam`): `GetAccountList` per `GET`, `CreateAccount`, `SetMemo`, `ResetLoginToken`, `DeleteAccount` per `POST` (Formular), jeweils `IGameServersService/<Methode>/v1/` auf `--steam-api-url` (Default `https://api.steampowered.com`). Der Key steht als Parameter `key` im Formular (bei `GET` in der Query); Fehlermeldungen enthalten nie die URL (Go-`url.Error` wird ersetzt) und den Key nie. Tokens haben einen eigenen Typ, der beim Formatieren `[redacted]` ausgibt. Tests gegen den zustandsbehafteten Fake `internal/steam/steamtest` (Accounts, Tokens, Ablauf, Memo, Fehlerinjektion).
* **Key:** `--steam-api-key-file` (Datei, im Cluster aus dem Secret `spawnpoint-steam`, Schlüssel `STEAM_API_KEY`), sonst `$STEAM_API_KEY`. Nur die Rolle `controller` liest ihn. Ohne Key läuft der Token-Pool nicht (Log beim Start); Server mit `steamToken: required` warten dann im Init-Zustand.
* **Metriken:** `spawnpoint_steam_accounts{phase}` (Gauge, beim Abruf aus dem Cache gezählt, Accounts ohne Phase als `Pending`), `spawnpoint_steam_api_errors_total{method}`.
* **Events:** `SteamAccountCreated`, `SteamAccountFailed`, `TokenReset`, `SteamAccountReleased`, `SteamAccountDeleted`, `OrphanDeleted` (am CR bzw. Log). Nie mit Token oder Key.
* **RBAC:** `steamserveraccounts` get/list/watch/create/patch/delete, `steamserveraccounts/status` patch, `steamserveraccounts/finalizers` update, `secrets` get/create/update (Token-Secrets, direkt von der API gelesen, nicht gecacht), dazu die bestehenden Rechte auf `servertemplates` und `gameservers`.

Flags der Rolle `controller` (M8):

|Flag|Default|Zweck|
|-|-|-|
|`--steam-api-key-file`|leer (`$STEAM_API_KEY`)|Steam-Web-API-Key, ohne Key kein Token-Pool|
|`--steam-api-url`|`https://api.steampowered.com`|Basis-URL (nur Tests und kind: Fake-Steam)|
|`--steam-app-id`|`730`|App der Game-Server-Accounts|
|`--steam-token`|`required`|`steamToken` für Templates ohne eigenen Wert|
|`--steam-pool-min`, `--steam-pool-reserve`, `--steam-pool-max`|`0`, `2`, `100`|Zielgröße (höchstens 1000, Valve-Grenze)|
|`--steam-pool-shrink-delay`|`1h`|Wartezeit, bevor überzählige Accounts gelöscht werden|
|`--steam-sync-interval`|`10m`|Abstand der Abgleiche mit `GetAccountList`|
|`--internal-api-url`|`http://spawnpoint-api.spawnpoint.svc.cluster.local:8082`|Interner API-Endpunkt für `token-claim` und `sidecar` (Abschnitt 9)|

## 7\. REST-API

Basis: `/v1`, JSON, Fehler als `application/problem+json` (RFC 9457, `type` als stabile URI `https://spawnpoint.sxcs.de/problems/<name>` oder `about:blank`). Auth: Bearer-JWT (OIDC-Client-Credentials über Authentik) mit Scopes, außer `/healthz` und `/readyz`. Vertrag: `api/openapi/spawnpoint.yaml` (OpenAPI 3.0.3, Version 0.2.3, Git-Tag `api-v0.2.3`; 0.2.1 begrenzt die Webhook-Wiederholungen, siehe „Umsetzung (M7)“, 0.2.2 nennt die Ingress-URLs, 0.2.3 führt 413 `payload-too-large` ein und beschreibt kurze Listen-Seiten, nicht promotbare Builds und das Ende von SSE-Streams), intern `api/openapi/internal.yaml`. Leitfaden für die Konventix-Seite: `docs/konventix-integration.md`.

Erreichbarkeit (05.10.2026): clusterintern unter `http://spawnpoint-api.spawnpoint.svc.cluster.local` (Service im Release-Namespace `spawnpoint`, dev `spawnpoint-dev`) und zusätzlich über den internen Ingress (Klasse `nginx`, 10.97.142.200, nur Clients aus 10.0.0.0/8) unter `https://spawnpoint-api.cloud.sxcs.de` (cs2-dev: `spawnpoint-api-dev.cloud.sxcs.de`), weil Konventix den clusterinternen Service nicht erreicht. Der Ingress leitet nur das Pfadpräfix `/v1` weiter; `/metrics`, `/healthz` und `/readyz` (gleicher Port, ohne Auth) und die internen Endpunkte (eigener Port) sind darüber nicht erreichbar. Die Authentifizierung bleibt unverändert (Bearer-JWT von Authentik). Chart: `api.ingress`, DNS-Eintrag im internen Resolver wie bei TMT2 (`docs/deployment.md`). Für die Client-Entwicklung ist in der OpenAPI-Datei zusätzlich ein lokaler Prism-Mock (`http://localhost:4010`) als Server eingetragen.

|Methode|Pfad|Zweck|Scope|
|-|-|-|-|
|GET|`/v1/templates`|Templates auflisten|`spawnpoint:leases`|
|GET|`/v1/templates/{name}`|Template mit aktivem Build und freien Servern|`spawnpoint:leases`|
|POST|`/v1/leases`|Lease anfordern. Header `Idempotency-Key` Pflicht. Antwort 202, Wiederholung 200|`spawnpoint:leases`|
|GET|`/v1/leases`|Leases auflisten (Resync), Filter `label` und `phase`, optional paginiert|`spawnpoint:leases`|
|GET|`/v1/leases/{id}`|Phase, Endpoint, Ablaufzeit|`spawnpoint:leases`|
|GET|`/v1/leases/{id}/credentials`|RCON- und Server-Passwort (auditiert, nur in `Ready`, sonst 409)|`spawnpoint:credentials`|
|POST|`/v1/leases/{id}/renew`|TTL verlängern, Body `{"ttlSeconds": n}`, Antwort 200|`spawnpoint:leases`|
|DELETE|`/v1/leases/{id}`|Freigeben, idempotent: 202 (läuft), 204 (existiert nicht)|`spawnpoint:leases`|
|GET|`/v1/capacity`|Ready- und vergebene Server pro Template|`spawnpoint:leases`|
|GET|`/v1/builds`|Builds und ihre Phasen|`spawnpoint:leases`|
|GET|`/v1/builds/{name}`|Ein Build, 404 wenn unbekannt|`spawnpoint:leases`|
|POST|`/v1/builds/{name}/promote`|Build manuell aktivieren (bei `buildPolicy: manual`), Body `{"template": "<name>"}`, Antwort 202|`spawnpoint:builds`|
|GET|`/v1/events`|Server-Sent Events|`spawnpoint:leases`|
|GET|`/healthz`, `/readyz`|Betrieb, ohne Auth|–|
|GET|`/metrics`|Prometheus, nicht Teil des OpenAPI-Vertrags|–|

Später: `POST /v1/reservations` (Kapazität vorab). `placement` ist im Lease-Request bereits als optionales, reserviertes Objekt vorhanden. Es muss fehlen oder leer sein, sonst 422 (`placement-unsupported`), damit kein Client ein ignoriertes Placement für wirksam hält.

Festlegungen der API:

* **Lease-ID:** `lease-` plus die ersten 8 Byte von SHA-256 über den `Idempotency-Key` (UTF-8), hex. Muster `^lease-[0-9a-f]{16}$`. Key: 1 bis 255 druckbare ASCII-Zeichen ohne Leerzeichen.
* **Idempotenz:** Die API speichert am Lease einen Hash des normalisierten Requests (Annotation `spawnpoint.sxcs.de/request-hash`, über `template`, `ttlSeconds`, `allocationDeadlineSeconds`, `labels`, `placement`). Neuer Key: 202 mit `Location`. Gleicher Key, gleicher Request: 200 mit dem aktuellen Lease, gleich in welcher Phase. Gleicher Key, anderer Request: 422 (`idempotency-key-mismatch`). Renew ändert den gespeicherten Hash nicht. Lease wird gerade freigegeben: 409 (`lease-releasing`). Nach abgeschlossener Freigabe existiert das Lease nicht mehr, derselbe Key erzeugt dann ein neues Lease mit derselben ID. Keys müssen deshalb pro Anforderung eindeutig sein.
* **Lease-Request:** `template` Pflicht. `ttlSeconds` optional (Default `defaultTTLSeconds` des Templates, mindestens 60, über `maxTTLSeconds` 422 `ttl-exceeds-max`). `allocationDeadlineSeconds` optional (Default 300, höchstens 3600). Unbekanntes Template 422 (`unknown-template`). Label-Präfixe `spawnpoint.sxcs.de/`, `agones.dev/`, `kubernetes.io/` und `k8s.io/` (auch Subdomains, wie in 5.2) sind reserviert, 422 (`reserved-label`). Syntaxfehler 400, Schemaverletzungen im Body 422 (`validation`).
* **Renew:** setzt die Gesamt-TTL ab `allocatedAt` (`expiresAt = allocatedAt + ttlSeconds`). Über `maxTTLSeconds` wird abgelehnt (422 `ttl-exceeds-max`), nicht gekappt. Kleiner als die aktuelle TTL: 422 (`ttl-decrease`), Renew verkürzt nie. Lease in `Released`, `Expired`, `Failed` oder in Freigabe: 409 (`lease-terminal`).
* **Release:** 202 ohne Body, wenn das Lease existiert (jede Phase, auch bei bereits laufender Freigabe). Aus `Pending`, `Allocating` oder `Ready` endet es in `Released` mit Event `lease.released`. Bei `Expired` oder `Failed` wird nur der Datensatz entfernt, ohne weiteres Event. 204, wenn kein Lease existiert. `GET` liefert danach kurz noch die alte Phase, dann `Released`, nach dem Aufräumen 404.
* **Credentials:** `rconPassword`, `serverPassword` (leerer String, wenn der Server keins hat). `Cache-Control: no-store`. Audit-Log mit Client-ID, Lease und Zeitpunkt, nie mit den Werten.
* **Promote:** Body `{"template": "<name>"}`, weil es pro Spiel mehrere Templates geben kann. Build nicht `Verified`: 409 (`build-not-verified`); ebenso ein `Verified`-Build, der gerade gelöscht wird (Retention, Abschnitt 8) oder dessen VolumeSnapshot fehlt, gelöscht wird oder nicht `readyToUse` ist. Template nicht `manual`: 409 (`template-not-manual`). Unbekanntes Template oder anderes Spiel: 422 (`unknown-template`, `game-mismatch`). Jeder `Verified`-Build ist erlaubt, auch ein älterer (Rollback). Erneutes Promote des aktiven Builds ist ein No-op. Antwort 202 mit dem Template; `activeBuild` wechselt, sobald der Template-Reconciler die Vorgabe übernommen hat.
* **Liste (`GET /v1/leases`):** Zweck ist der Resync von Konventix nach Ausfällen oder verpassten Webhooks. Liefert alle noch existierenden Leases (auch terminale Phasen), sortiert nach ID, als `{"items": [Lease], "continue": "..."}`. Filter `label`: Label-Selektor in Kubernetes-Syntax, beschränkt auf Gleichheit (`key=value` bzw. `key==value`, kommagetrennt, UND-verknüpft, z. B. `konventix.match-id=4711`); andere Operatoren oder Syntaxfehler 400 (`invalid-label-selector`). Filter `phase`: wiederholbar, ODER-verknüpft. Paginierung optional wie bei Kubernetes-Listen: ohne `limit` alles in einer Antwort; mit `limit` (1 bis 500) höchstens so viele Einträge und, falls weitere existieren, ein opakes `continue`-Token für die nächste Seite (mit denselben Filtern). Eine Seite kann weniger Einträge als `limit` enthalten, auch keine, und trotzdem ein `continue`-Token tragen; erst eine Antwort ohne `continue` beendet die Liste. Seiten einer Liste gehören zum selben konsistenten Stand. Abgelaufenes Token 410 (`continue-expired`, Liste neu beginnen), kaputtes Token 400 (`invalid-continue`).
* **Build (`GET /v1/builds/{name}`):** ein `Build` wie in der Liste, 404 wenn unbekannt.
* **Autorisierung:** Authentik ist der einzige Aussteller. Spawnpoint prüft das JWT lokal: Signatur gegen die JWKS aus dem Discovery-Dokument von Authentik (`<issuer>/.well-known/openid-configuration`, gecacht, bei unbekannter `kid` neu geladen), `iss`, `aud`, `exp`, `nbf`. Authentik ruft Spawnpoint nie auf. `aud` muss die Client-ID des Authentik-OAuth2-Providers für Spawnpoint enthalten (in Spawnpoint konfigurierbar). Scopes stehen im Claim `scope` (durch Leerzeichen getrennt):
  * `spawnpoint:leases`: Templates, Kapazität und Builds lesen; Leases anlegen, lesen, auflisten, verlängern, freigeben; SSE.
  * `spawnpoint:credentials`: `GET /v1/leases/{id}/credentials`.
  * `spawnpoint:builds`: `POST /v1/builds/{name}/promote`.

  Konventix bekommt `spawnpoint:leases` und `spawnpoint:credentials`, `spawnpoint:builds` nur Betreiber-Clients. In OpenAPI als `oauth2`-Schema `authentik` (Flow `clientCredentials`, `tokenUrl` als Platzhalter für `https://<authentik>/application/o/token/`) mit `security` an jeder Operation.
* **Fehlercodes allgemein:** 401 ungültiges oder fehlendes Token, 403 gültiges Token ohne den nötigen Scope (`insufficient-scope`, `WWW-Authenticate: Bearer error="insufficient_scope", scope="..."`), 503 mit `Retry-After`, wenn die Kubernetes-API nicht erreichbar ist. Kein Rate-Limit, daher kein 429.

Umsetzung (M7):

* **Rolle `api`** (`--role=api`): eigener Manager ohne Leader-Election und ohne Controller, Cache (Informer) nur für `--namespace` (Spiel-Namespace, Default `cs2`) und nur für `ServerTemplate`, `GameBuild` und `ServerLease`; Secrets werden nie gecacht. Ein Listener `--api-bind-address` (Default `:8080`) bedient `/v1/...`, `/healthz`, `/readyz` (bereit = Informer synchronisiert und JWKS geladen) und `/metrics` (ohne Auth, nur per NetworkPolicy geschützt). Kein `WriteTimeout` (SSE); beim Beenden enden offene Streams. Weitere Flags: `--oidc-issuer-url`, `--oidc-audience` (beide Pflicht).
* **Code:** `oapi-codegen` v2.8.0 (Makefile-Muster `go-install-tool`, `make generate-api`, Teil von `make generate`) erzeugt Modelle, `net/http`-ServeMux-Router und Strict-Server-Interface nach `internal/api/gen` (nie von Hand ändern, Konfiguration `internal/api/gen/oapi-codegen.yaml`). Handler in `internal/api`.
* **Kette pro Anfrage:** Routing über den eingebetteten Vertrag (kin-openapi), unbekannter Pfad 404, falsche Methode 405 (`about:blank`) → bei Operationen mit `security` Bearer-Token und Scope (Scope aus dem Vertrag gelesen, nicht doppelt gepflegt) → bei Operationen mit Request-Body Größengrenze 64 KiB (`http.MaxBytesReader`, auch ohne `Content-Length`; größer: 413 `payload-too-large`, vor jeder Validierung) → Validierung gegen den Vertrag (kin-openapi `openapi3filter`, ohne Defaults einzusetzen) → Handler. Abbildung der Validierungsfehler: `Idempotency-Key` fehlt oder kaputt 400 `idempotency-key-missing`; andere Parameter 400 `about:blank` mit `invalidParams`; Body kein JSON, falscher Content-Type oder fehlend 400 `about:blank`; Schemaverletzung im Body 422 `validation` mit `invalidParams` (`name` als Punkt-Pfad, z. B. `labels.a`). Label-Schlüssel (Syntax wie Kubernetes) prüft der Handler: 422 `validation`, reservierte Präfixe 422 `reserved-label`.
* **Auth:** JWT-Prüfung mit `github.com/go-jose/go-jose/v4` (gepflegt, bereits indirekte Abhängigkeit, Basis von `go-oidc`) plus eigener kleiner JWKS-Cache. Begründung gegen `go-oidc`: dessen Verifier ist für ID-Tokens gebaut, hat einen festen `nbf`-Spielraum und kein zeitlich begrenztes Nachladen bei unbekannter `kid` und keinen Bereitschafts-Hook; `jwx/v3` bringt einen deutlich größeren Abhängigkeitsbaum. Ablauf: Discovery `<issuer ohne abschließendes />/.well-known/openid-configuration`, `issuer` im Dokument muss exakt `--oidc-issuer-url` sein; JWKS beim Start (Wiederholung mit Backoff bis 1 min, solange nicht bereit), danach alle 15 min, bei unbekannter `kid` höchstens ein Ladeversuch alle 10 s (gezählt ab Beginn des letzten Versuchs, fehlgeschlagene zählen mit; wartende Anfragen reihen sich nicht hinter einen laufenden Versuch ein), eine danach weiter unbekannte `kid` wird 30 s lang ohne neuen Versuch abgelehnt. Algorithmen nur `RS256` und `ES256`; `iss` exakt, `aud` muss `--oidc-audience` enthalten, `exp` Pflicht, `exp`/`nbf`/`iat` mit 30 s Spielraum. Scopes aus `scope` (Leerzeichen-getrennt, eine JSON-Liste wird auch akzeptiert). 401 mit `WWW-Authenticate: Bearer realm="spawnpoint"` (ohne Token) bzw. `..., error="invalid_token"`; der Ablehnungsgrund steht nur im Log (Debug).
* **Lesen:** Templates und Builds aus dem Cache (ein `NotFound` eines Templates wird direkt bei der API bestätigt). Leases (`GET`, `POST`, Renew, `DELETE`, Credentials, Liste) und Credentials-Secrets direkt von der API (`APIReader`), damit ein gerade angelegtes Lease sofort gefunden wird und die Liste Kubernetes-Continue-Tokens nutzen kann. Promote liest Build und Template ebenfalls direkt.
* **Lease anlegen:** Prüfreihenfolge `placement` (422) → Label-Schlüssel (422) → vorhandenes Lease mit dem Namen aus dem Key (dann: in Freigabe oder `Released` 409 `lease-releasing`, anderer Request-Hash 422 `idempotency-key-mismatch`, sonst 200) → Template (422 `unknown-template`) → TTL (Default `defaultTTLSeconds`, über `maxTTLSeconds` 422) → `Create`. `AlreadyExists` (gleichzeitige Anfrage) wird wie eine Wiederholung beantwortet. Request-Hash: SHA-256 (hex) über das kanonische JSON `{"template","ttlSeconds","allocationDeadlineSeconds","labels","placement"}` mit genau den gesendeten Feldern (fehlende fehlen, Map-Schlüssel sortiert); explizit gesendete Defaults ergeben also einen anderen Hash. Das Lease bekommt das Label `spawnpoint.sxcs.de/template`, `spec.labels` aus dem Request und `allocationDeadlineSeconds` nur, wenn gesendet (sonst CRD-Default 300).
* **Renew:** Lease in `Released`/`Expired`/`Failed` oder in Freigabe 409 `lease-terminal`; über `maxTTLSeconds` 422 (ohne Template keine Obergrenze, wie im Reconciler); kleiner 422 `ttl-decrease`; gleich: 200 ohne Schreiben; sonst Merge-Patch von `spec.ttlSeconds` mit `resourceVersion` (bei Konflikt bis zu drei Versuche, dann 503).
* **Release:** `DELETE` mit UID-Vorbedingung; existiert das Lease nicht (mehr) 204, sonst 202 (auch bei laufender Freigabe, ohne erneutes Löschen).
* **Credentials:** 200 nur in `Ready` ohne `deletionTimestamp`, mit `credentialsRef` und einem Secret, das per OwnerReference (Controller) zum Lease gehört und ein nicht leeres `rconPassword` hat; sonst 409 `lease-not-ready`. Audit-Zeile (Logger `audit`) bei jedem Aufruf mit Client-ID (`client_id`, sonst `azp`, sonst `sub`), `sub`, Lease, Zeit und Ergebnis (`granted`, `not ready`, `not found`), nie mit Werten.
* **Liste:** Filter `label` (nur `=`/`==`) und `phase` gelten für `spec.labels` bzw. `status.phase` (ohne Phase zählt `Pending`). Weil Kubernetes darauf nicht selektieren kann, filtert die API selbst und füllt eine Seite aus so vielen Kubernetes-Seiten (Kubernetes-`limit` = fehlende Einträge) wie nötig, höchstens aber 10 pro Anfrage; danach geht die Seite kürzer (auch leer) mit `continue`-Token zurück, damit ein kleines `limit` mit seltenen Treffern nicht alle Leases in Mini-Seiten durchläuft. Das `continue`-Token ist base64url-JSON aus dem Kubernetes-Continue-Token und einem Hash der Filter: anderes Filter oder kaputtes Token 400 `invalid-continue`, von Kubernetes abgelehntes Token 400 `invalid-continue`, abgelaufenes (Kubernetes 410) 410 `continue-expired`. Die letzte Seite kann leer sein, wenn die Treffer genau mit einer Seite enden (wie bei Kubernetes).
* **Promote:** 404 Build → 422 `unknown-template` → 422 `game-mismatch` → 409 `template-not-manual` → 409 `build-not-verified` (Phase, `deletionTimestamp` des Builds, sein Snapshot per API-Reader ohne Cache; dafür `volumesnapshots get` in der Role der api) → `spec.promotedBuild` per Merge-Patch mit `resourceVersion` (ist es schon gesetzt: No-op). Antwort 202 mit dem Template.
* **503:** Jeder unerwartete Fehler der Kubernetes-API (Timeout, Verbindung, 5xx, auch RBAC-Fehler) ergibt 503 `about:blank` mit `Retry-After: 5`, der Fehler steht im Log.
* **SSE:** Jede API-Replica hängt sich an ihre eigenen Informer für `ServerLease` und `GameBuild` und leitet bei einem Update mit geändertem `status.phase` das Event mit derselben Funktion wie der Controller ab (`internal/notify`, gleiche ID und `occurredAt`). Die Anfangsliste und Löschungen erzeugen keine Events. Pro Stream ein Puffer von 64 Events; ist er voll, verpasst der Stream Events (best effort). `: keepalive` alle 15 s, Header `Cache-Control: no-cache`, `X-Accel-Buffering: no`.
* **Metriken der API:** `spawnpoint_api_requests_total{operation,code}` und `spawnpoint_api_request_duration_seconds{operation}` (ohne den SSE-Stream).
* **RBAC:** Die API hat eigene Marker (`internal/api/rbac.go`) und eine eigene, generierte Role `spawnpoint-api` im Namespace `cs2` (`config/rbac/api/role.yaml`, eigener `controller-gen`-Lauf in `make manifests`; der Controller-Lauf liest nur `./api`, `./cmd` und `./internal/controller`): `servertemplates` get/list/watch/patch, `gamebuilds` get/list/watch, `serverleases` get/list/watch/create/patch/delete, `secrets` get (RBAC kann das nicht auf `<lease>-credentials` einschränken). `controller-gen` erzeugt die Controller-Regeln weiterhin als ClusterRole `manager-role` (`config/rbac/role.yaml`); das Helm-Chart gewährt genau diese Regeln als Role `spawnpoint-controller` im Spiel-Namespace, gebunden an den ServiceAccount im Release-Namespace (Abschnitt 19, `docs/deployment.md`).
* **Tests:** Handler-Tests gegen envtest mit einem Fake-Issuer (`internal/api/oidctest`, erzeugte Schlüssel, Discovery und JWKS) für jeden Endpunkt und jeden Problem-Typ des Vertrags (der Testlauf schlägt fehl, wenn einer fehlt); jede Antwort wird gegen den Vertrag validiert (Status dokumentiert, Header, Body). `make kind-api-smoke` prüft den ganzen Weg auf kind (Abschnitt 14).

### Interne Endpunkte (nur aus dem Cluster)

|Methode|Pfad|Zweck|
|-|-|-|
|POST|`/internal/v1/tokens/claim`|GSLT für einen GameServer anfordern. Auth über projiziertes ServiceAccount-Token (TokenReview), GameServer-Name aus der Downward API. Idempotent pro GameServer|
|POST|`/internal/v1/rcon-password`|RCON-Passwort des eigenen GameServers hinterlegen (Secret `<gameserver>-rcon`). Gleiche Auth wie der Claim. Idempotent pro GameServer und Passwort|

Die internen Endpunkte sind nur aus dem Spiel-Namespace der CS2-Pods erreichbar (NetworkPolicy der API im Release-Namespace mit `namespaceSelector` auf den Spiel-Namespace) und nicht über den externen Ingress. Der Controller gibt token-claim und dem Sidecar die Adresse `http://spawnpoint-api.<Release-Namespace>.svc.cluster.local:8082` mit (`--internal-api-url`). Seit dem RCON-Endpunkt braucht jeder GameServer den internen Listener; das Chart rendert mit `api.internal.enabled: false` nicht mehr.

Festlegungen Token-Claim:

* Token: projiziertes ServiceAccount-Token mit Audience `spawnpoint-internal`, geprüft per `TokenReview` für diese Audience; `status.audiences` der Antwort muss sie enthalten (eine leere Liste genügt nicht: 401). Verlangt werden der konfigurierte ServiceAccount der Gameserver-Pods in `cs2` und ein an einen Pod gebundenes Token (`authentication.kubernetes.io/pod-name` und `pod-uid`), dessen Pod mit dieser UID noch existiert und zu einem GameServer gehört.
* Body `{"gameServer": "<name>"}`, Name per Downward API (`metadata.name`, bei Agones gleich dem GameServer-Namen). Er muss dem Pod-Namen aus dem Token entsprechen, sonst 403 (`game-server-mismatch`). So kann ein Pod nur für sich selbst ein Token holen.
* Antwort 200 mit `gameServer`, `account`, `appId`, `token`, beim ersten und bei jedem weiteren Claim desselben GameServers gleich. `Cache-Control: no-store`, der Response-Body wird nie geloggt.
* Kein freier Account und keiner erzeugbar (Pool leer, Steam nicht erreichbar): 503 mit `Retry-After` (`token-pool-exhausted`). GameServer unbekannt: 404. Ungültiges Token: 401.

Umsetzung (M8):

* **Eigener Listener** der Rolle `api`: `--internal-bind-address` (Default `:8082`, leer schaltet ab) bedient nur `/internal/v1/...` (alles andere 404), damit eine NetworkPolicy diesen Port auf die Gameserver-Pods in `cs2` beschränken kann, ohne den REST-Port zu öffnen. Metriken laufen über den Haupt-Listener (`spawnpoint_api_requests_total{operation="claimToken"}`). Code: `oapi-codegen` erzeugt `internal/api/internalgen` aus `internal.yaml` (Teil von `make generate-api`), Handler in `internal/api`. Vertrag unverändert (0.1.0).
* **Kette:** Routing über den Vertrag (404/405 `about:blank`) → Bearer-Token → `TokenReview` mit Audience `--internal-audience` (Default `spawnpoint-internal`): nicht authentifiziert oder andere Audience 401 (`WWW-Authenticate: Bearer realm="spawnpoint-internal"`), Fehler der Kubernetes-API 503 → Benutzer muss `system:serviceaccount:<--namespace>:<--gameserver-service-account>` sein (Default `agones-sdk`: Agones gibt GameServer-Pods ohne eigenen ServiceAccount seinen SDK-ServiceAccount, 9), und das Token muss an einen Pod gebunden sein (`authentication.kubernetes.io/pod-name`, `pod-uid`), sonst 403 `about:blank` → Validierung des Bodys (400 `about:blank`, auch bei Schemaverletzung, der Vertrag kennt kein 422) → Handler.
* **Handler:** `gameServer` ≠ Pod-Name aus dem Token: 403 `game-server-mismatch`. Pod (direkt von der API) fehlt, hat eine andere UID oder gehört nicht per Controller-OwnerReference zu einem GameServer dieses Namens: 403 `about:blank`. GameServer fehlt oder wird gelöscht: 404. Die OwnerReference muss die UID des aktuellen GameServers tragen (GameServer direkt von der API gelesen); ein Pod eines früheren GameServers gleichen Namens: 403 `about:blank`.
* **Claim:** Accounts direkt von der API listen (kein Cache, damit gerade geschriebene Zuweisungen sichtbar sind). Ist schon ein Account diesem GameServer zugewiesen, gilt der mit dem kleinsten Namen (Wiederholung, 200). Sonst die `Free`-Accounts mit `TokenReady=True`, ohne `deletionTimestamp`, in einer pro GameServer festen Reihenfolge (FNV-Hash aus GameServer- und Account-Name; verschiedene GameServer versuchen meist verschiedene Accounts, zwei Claims desselben GameServers dieselben): Status-Merge-Patch mit `resourceVersion` (`Assigned`, `assignedTo`, `assignedAt`). Konflikt: neu listen (der Konkurrent könnte derselbe GameServer sein) und weiter, höchstens 10 Runden, dann 503 `about:blank`. Token aus dem Secret (direkt gelesen); fehlt es, 503. Kein freier Account: 503 `token-pool-exhausted`, `Retry-After: 10`. Zwei verschiedene GameServer bekommen so nie denselben Account (`resourceVersion`). Zwei gleichzeitige Claims desselben GameServers (Client-Timeout und Wiederholung) können im Extremfall zwei Accounts belegen; beide bleiben bis zum Löschen des GameServers zugewiesen, geteilt wird keiner.
* **Logs:** Audit-Zeile (Logger `audit`) pro Claim mit GameServer, Pod, Account und Ergebnis, nie mit dem Token. Request- und Response-Bodies dieses Endpunkts werden nie geloggt. Antwort mit `Cache-Control: no-store`.
* **RBAC** (Marker in `internal/api/rbac.go`, generiert nach `config/rbac/api/role.yaml`): Role `spawnpoint-api` in `cs2` zusätzlich `pods` get, `gameservers` get, `steamserveraccounts` get/list, `steamserveraccounts/status` patch (`secrets` get gab es schon). Dazu die **einzige clusterweite Berechtigung** der API, ClusterRole `spawnpoint-api` mit `tokenreviews` create (`authentication.k8s.io`): `TokenReview` ist nicht namespaced und lässt sich nicht enger fassen; das Recht erlaubt nur, Tokens prüfen zu lassen, und gibt keinen Lesezugriff.
* **Tests:** envtest mit echtem `TokenReview` (pod-gebundene Tokens per `TokenRequest`) für 401/403/404/200, parallele Claims (Goroutinen, nie zweimal derselbe Account), Idempotenz, Pool leer (503) und Validierung jeder Antwort gegen `internal.yaml`.

Festlegungen RCON-Passwort (löst den PoC per Annotation ab, Abschnitt 19; Vertrag `internal.yaml` 0.2.0):

* **Zweck:** Der Sidecar hinterlegt das Passwort, das `rcon-init` erzeugt hat, bevor er `Ready()` ruft; der Lease-Reconciler kopiert es von dort ins Credentials-Secret des Leases. Das Passwort steht damit nie in einer Annotation, im Status oder in einem Event; lesen kann es nur, wer Secrets im Spiel-Namespace lesen darf.
* **Auth und Prüfung:** wie beim Token-Claim (TokenReview mit Audience `spawnpoint-internal`, ServiceAccount `--gameserver-service-account`, pod-gebundenes Token, Pod existiert mit dieser UID und gehört per Controller-OwnerReference mit dessen UID zum GameServer). `gameServer` ≠ Pod-Name aus dem Token: 403 `game-server-mismatch`, so kann ein Pod nur das Passwort seines eigenen GameServers setzen. GameServer fehlt oder wird gelöscht: 404.
* **Body** `{"gameServer": "<name>", "password": "<passwort>"}` (Passwort 16 bis 128 Zeichen `[A-Za-z0-9]`, `rcon-init` erzeugt 32 Hex-Zeichen). Schemaverletzung 400 `about:blank`, die Meldung nennt nie den Wert.
* **Secret** `<gameserver>-rcon` im Spiel-Namespace: `immutable: true`, Typ `Opaque`, Schlüssel `rconPassword`, Labels `app.kubernetes.io/name` und `app.kubernetes.io/managed-by` (`spawnpoint`) und `spawnpoint.sxcs.de/gameserver`, OwnerReference (Controller, ohne `blockOwnerDeletion`, das bräuchte `update` auf `gameservers/finalizers`) auf den GameServer; der Garbage Collector löscht es mit dem GameServer.
* **Idempotenz:** Anlegen; existiert das Secret schon und gehört diesem GameServer (UID), gilt dasselbe Passwort (konstanter Vergleich) als Erfolg (200, Wiederholung oder Neustart des Sidecars), ein anderes als 409 `rcon-password-conflict`: Ein Server wechselt sein Passwort nie, das Secret wird nie überschrieben. Ein gleichnamiges Secret ohne passende OwnerReference: 409. Gehört es einem früheren GameServer gleichen Namens (andere UID, Garbage Collection steht aus): 503 mit `Retry-After: 5`.
* **Antwort** 200 `{"gameServer", "secret"}` ohne Passwort, `Cache-Control: no-store`. Audit-Zeile (Logger `audit`) `RCON password stored`/`RCON password rejected` mit GameServer, Pod, Secret und Ergebnis, nie mit dem Passwort; Request-Bodies werden nie geloggt.
* **RBAC:** Role `spawnpoint-api` zusätzlich `secrets` create (kein `update`/`delete`, weil das Secret unveränderlich ist und nie ersetzt wird). Der Controller liest es mit dem schon vorhandenen `secrets` get.
* **Tests:** envtest mit echtem `TokenReview`: Auth-Matrix (401 ohne oder mit ungültigem Token und fremder Audience, 403 fremder ServiceAccount, ungebundenes Token, fremder GameServer, Pod ohne GameServer), Validierung, 200 und Secret-Eigenschaften, Wiederholung 200, anderes Passwort 409, fremdes Secret 409, Secret eines früheren GameServers 503, gleichzeitige Aufrufe, kein Passwort in Antworten oder Logs, jede Antwort gegen `internal.yaml` validiert.

Beispiel `POST /v1/leases`:

```json
{
  "template": "cs2-competitive",
  "ttlSeconds": 7200,
  "labels": { "konventix.match-id": "4711" }
}
```

Antwort 202 (vollständiges Lease, hier gekürzt):

```json
{ "id": "lease-d74377905d39a64b", "template": "cs2-competitive", "phase": "Pending" }
```

Idempotenz: Der Lease-Name wird aus einem Hash des `Idempotency-Key` gebildet. Ein zweiter Request mit demselben Key und demselben Body liefert das bestehende Lease mit 200 zurück (Details siehe Festlegungen oben).

### Events

Typen: `lease.ready`, `lease.failed`, `lease.expired`, `lease.released`, `build.verified`, `build.failed`.

Zustellung:

* Webhook an eine konfigurierte Konventix-URL, Header `X-Spawnpoint-Event-Id` (für Deduplizierung) und `X-Spawnpoint-Signature: sha256=<HMAC des Bodys>`. Retry mit Backoff. Der Zustellzustand steht im CR-Status (`status.notifiedPhase`, siehe 6.1). Die Event-ID wird deterministisch aus Ressourcenname, UID und Phase gebildet, damit Wiederholungen dedupliziert werden können.
* SSE unter `/v1/events` für Dashboards und Debugging.

Festlegungen Events:

* Event-ID: `evt-` plus die ersten 8 Byte von SHA-256 über `<Ressourcenname>/<UID>/<Phase>`, hex. UID ist `metadata.uid` der Ressource. Beispiel: `lease-d74377905d39a64b/3f1c2a9e-7b4d-4e8a-9c61-2d5f0b8e4a17/Ready` ergibt `evt-4d626fb99c8e25d5`. Die UID ist nötig, weil ein nach vollständiger Freigabe wiederverwendeter Idempotency-Key denselben Lease-Namen ergibt; ohne UID hätte das neue Lease dieselben Event-IDs und Konventix würde seine Events als Duplikate verwerfen. `occurredAt` ist der Zeitpunkt des Phasenwechsels, Wiederholungen sind also bytegleich.
* Signatur: HMAC-SHA256 über den rohen Body, hex in Kleinbuchstaben. 2xx gilt als Bestätigung. Alles andere, Timeout (10 s) oder Verbindungsfehler: Retry mit exponentiellem Backoff (1 s, verdoppelnd, höchstens 5 min Abstand), begrenzt durch `--webhook-give-up` (Default 1 h ab dem Phasenwechsel, Vertrag 0.2.1; danach gibt Spawnpoint das Event auf, siehe 6.1).
* Zustellung mindestens einmal, aber nur für die aktuelle Phase: Wechselt eine Ressource weiter, bevor ein älteres Event bestätigt wurde, entfällt das ältere. Keine Reihenfolge über Ressourcen hinweg.
* Envelope: `id`, `type`, `occurredAt`, genau eines von `lease` oder `build`, `labels` (nur bei Lease-Events, die Labels des Leases).
* SSE: Format `id: <Event-ID>`, `event: <Typ>`, `data: <Event als JSON>`, alle 15 s ein Kommentar `: keepalive`. Best effort ohne Replay, `Last-Event-ID` wird ignoriert, jede API-Replica sendet unabhängig. Ein Stream endet, wenn das Token, mit dem er geöffnet wurde, abläuft (`exp`); der Client verbindet sich mit einem frischen Token neu. Pro Replica höchstens `--api-max-event-streams` (Default 100) offene Streams, darüber 503 mit `Retry-After`.
* OpenAPI 3.0 kennt keine `webhooks`. Der Webhook ist in `info.description` und als Erweiterung `x-webhooks` beschrieben.

Payload (Beispiel):

```json
{
  "id": "evt-4d626fb99c8e25d5",
  "type": "lease.ready",
  "occurredAt": "2026-10-04T18:00:03Z",
  "lease": "lease-d74377905d39a64b",
  "labels": { "konventix.match-id": "4711" }
}
```

Credentials sind nie Teil eines Events.

## 8\. Speicher und Updates (Ceph)

* Ein dauerhaftes **Basis-PVC** (RBD, RWO) enthält die CS2-Spieldateien. Nur der Build-Job schreibt darauf, bevorzugt inkrementell per steamcmd (Delta-Download).
* **steamcmd-Verhalten (M2, 05.10.2026):**
  * Ein anonymes Delta-Update auf einen neuen Build scheitert reproduzierbar mit `Failed to get manifest request code, 'Access Denied'` für die Depots 2347770 und 2347773 (`Error! App '730' state is 0x6`, Exit 8). Eine anonyme Vollinstallation desselben Builds funktioniert.
  * Nach dem Fehlschlag steht `StateFlags 6` / `UpdateResult 6` im `appmanifest_730.acf`; jeder weitere Lauf bricht ohne Download ab.
  * Fehlt das App-Manifest, behandelt steamcmd das Verzeichnis als Neuinstallation und **löscht die vorhandenen Spieldateien**, bevor es neu herunterlädt. Eine Vollinstallation reserviert vorab den vollen Platz (rund 61 GB).
  * **Revalidierung statt Vollinstallation (Test 07.10.2026, `cs2-dev`, Klon des Snapshots `cs2-25687242` → Build 25738536):** Das `Access Denied` betrifft den Manifest-Request-Code des *installierten* Builds, den steamcmd für das Delta braucht. Leert man nur den Block `InstalledDepots` im App-Manifest (Manifest bleibt, `StateFlags 4`), braucht steamcmd ihn nicht mehr: `validate` scannt die Dateien auf der Platte gegen den neuen Build (rund 500 s für 73 GB, `found 3111/25 matching files (72.08 GB/73.42 GB)`), lädt nur die abweichenden Chunks (1359 Chunks, rund 1 GB, unter einer Minute) und committet `3136 updated, 0 moved, 0 deleted files`. Nichts wird gelöscht, die Laufzeit entspricht etwa der Vollinstallation, der Steam-Traffic sinkt aber von rund 61 GB auf rund 1 GB (wichtig bei knappem LAN-Uplink).
  * Folgerung für den Build-Job: erst Delta versuchen; bei `Access Denied` (im `content_log.txt`) revalidieren; erst wenn auch das mit `Access Denied` scheitert, gezielt Vollinstallation (Manifest, `downloading/` und `temp/` entfernen, erneut `app_update`). Das ist zulässig, weil der vorige Stand im Snapshot des letzten Builds liegt. Das Manifest nie in anderen Fällen löschen.
* **Größe:** Basis-PVC mindestens doppelte Installationsgröße, derzeit 200Gi (Installation rund 69 GB). Klone fordern mindestens die `restoreSize` des Snapshots an (200Gi, Klone bleiben thin).
* Pro verifiziertem Build ein **VolumeSnapshot** `cs2-<buildid>`.
* Server klonen immer von einem Snapshot des Basis-PVC, nie von einem Klon. Damit bleibt die Clone-Tiefe bei eins (ceph-csi hat Clone-Depth-Limits, ab denen geflattened wird).
* Klon pro Server: generic ephemeral volume im Pod-Template mit `dataSource` auf den Snapshot. Agones kennt keine `volumeClaimTemplates` pro GameServer, daher ist das der vorgesehene Weg. **Im Prototyp bestätigt (04.10.2026):** Fleet `cs2` im Namespace `cs2`, Klon-PVC sofort gebunden, rund 25 s vom Anlegen des GameServers bis `Ready` (davon der Großteil CS2-Start).
* Cluster-Bestand: Basis-PVC auf StorageClass `ceph-rbd-retain`, Klone auf `ceph-rbd`, VolumeSnapshotClass `csi-rbd-snap` (`deletionPolicy: Delete`). ceph-csi-rbd 3.17.1, Snapshot-Controller v8.5.
* **Snapshot-Löschung geprüft (05.10.2026, `cs2-dev`, ceph-csi 3.17.1):** Ein VolumeSnapshot lässt sich löschen, während ein Klon davon gemountet ist. Der Klon bleibt les- und schreibbar, auch nach Löschen des Quell-PVC, und lässt sich neu mounten. Retention darf also alte Build-Snapshots löschen, auch wenn `Allocated`-Server noch auf Klonen davon laufen. Nicht geprüft (kein Ceph-Zugriff): ob ceph-csi intern ein RBD-Image bis zum Löschen des letzten Klons aufbewahrt.
* Demos und Logs nicht in den Klon schreiben (separates Volume oder S3-Upload im `post.sh`).
* **Retention** (Build-Controller, eigener Reconciler `buildretention` pro Spiel): Behalten werden pro Spiel der neueste Build (gleich welche Phase; ein gescheiterter neuester Build bleibt sichtbar für `SpawnpointBuildDrift`, und der Versionswächter legt ihn nicht erneut an), die `--build-retention-keep` (Default 3) neuesten `Verified`-Builds (Reihenfolge wie in 5.1: numerische `buildId`, dann Name), jeder Build, der bei einem Template `status.activeBuild` oder `spec.promotedBuild` ist, und jeder Build, den ein GameServer noch nutzt (Label `spawnpoint.sxcs.de/gamebuild` oder ein Klon seines Snapshots im Pod-Template). Alle anderen `Verified`- und `Failed`-Builds löscht der Controller, sobald `--build-retention-grace` (Default 24h) seit `status.finishedAt` (Rückfall: `creationTimestamp`) vergangen ist, zusammen mit ihrem VolumeSnapshot (`status.snapshotName`, sonst der Build-Name; nur wenn die Annotation `spawnpoint.sxcs.de/gamebuild` auf den Build zeigt, ein fremder Snapshot gleichen Namens bleibt). Builds in Arbeit (`Pending` bis `Verifying`) löscht er nie. Unmittelbar vor dem Löschen liest der Reconciler die ServerTemplates erneut direkt vom API-Server (nicht aus dem Cache) und behält den Build, wenn er inzwischen `status.activeBuild` oder `spec.promotedBuild` eines Templates ist (Promote zwischen Cache-Stand und Löschen); umgekehrt lehnt Promote einen Build ab, der gerade gelöscht wird oder keinen bereiten Snapshot hat (Abschnitt 7). Reihenfolge: erst der Snapshot, dann das GameBuild (mit UID- und resourceVersion-Precondition), damit kein Snapshot ohne GameBuild zurückbleibt; ein abgebrochener Lauf holt das Löschen beim nächsten nach. Der Reconciler läuft bei jeder Änderung eines GameBuilds oder Templates des Spiels und sonst per `RequeueAfter` (spätestens stündlich, früher, wenn die Wartezeit eines Builds endet). Event `BuildDeleted` (Normal) am GameBuild, Metrik `spawnpoint_builds_deleted_total{game,phase}`. `--build-retention-keep=0` schaltet die Retention ab. Chart-Werte `controller.buildRetention.keep`/`grace`.

Update-Ablauf: Versionswächter → `GameBuild` → Job → Snapshot → Verifikation → Template-Reconciler patcht Fleet → `RollingUpdate` ersetzt `Ready`-Server.

Event-Policy: Spieler mit aktualisiertem Client können sich in der Regel nicht mit Servern auf altem Build verbinden. Während Events daher Bauen und Verifizieren automatisch, Aktivierung per `promote` (`buildPolicy: manual`). Außerhalb von Events `auto`.

## 9\. CS2-Pod und Sidecar

Pod-Template (vom Template-Reconciler erzeugt):

* Container `cs2` (`joedwards32/cs2`, Version gepinnt), läuft als uid 1000, `fsGroup: 1000`.
* Container `sidecar` (Spawnpoint-Image, Rolle `sidecar`).
* Volume `cs2-data` (ephemeral, Klon des aktiven Snapshots) auf `/home/steam/cs2-dedicated`.
* Env u. a.: `CS2\_SERVER\_HIBERNATE=0`, `CS2\_RCONPW`. `SRCDS\_TOKEN` steht nicht im Template, sondern kommt aus dem initContainer.
* initContainer `token-claim`: ruft `POST /internal/v1/tokens/claim` auf und schreibt das GSLT in ein gemeinsames `emptyDir`. `pre.sh` exportiert es als `SRCDS\_TOKEN`. Schlägt der Claim fehl, bleibt der Pod im Init-Zustand und versucht es erneut. Mit `steamToken: required` (Default, 5.1) startet kein Server ohne Token; mit `steamToken: disabled` entfällt der initContainer (LAN-Betrieb).
* Das automatische Steam-Update beim Containerstart entfällt: Ein angepasster `entry.sh` mit dem Schalter `CS2\_SKIP\_UPDATE=1` überspringt den steamcmd-Aufruf. **Spawnpoint besitzt diesen Patch:** Das Skript liegt im Repo (`internal/controller/assets/cs2-entry.sh`, per `go:embed` im Binary), der Controller hält es in der ConfigMap `spawnpoint-cs2-entry` im Namespace `cs2` aktuell (anlegen oder überschreiben, sobald der Inhalt abweicht). Die ConfigMap hat keine OwnerReference, weil Test-Pods und (ab M5) die Fleets aller Templates sie mounten (`subPath` auf `/home/steam/entry.sh`, Modus 0555); laufende Pods behalten ihre Fassung. Das Skript muss zum gepinnten `joedwards32/cs2`-Image passen und wird mit dessen Digest zusammen aktualisiert.
* RCON: Source-RCON-Protokoll über TCP 27015 (CS2 mit `-usercon`). Spawnpoint bringt einen eigenen kleinen Client mit (`internal/rcon`, ohne Fremdbibliothek): Login, Befehl, Antworten über mehrere Pakete (Ende per kurzer Ruhepause, optional per gespiegeltem Leerpaket), Paketgröße begrenzt. Der Verifikationslauf (Abschnitt 6.3) und später der Sidecar (M9) nutzen ihn.
* Alle Images mit festem Tag oder Digest, nie `:latest` (der Prototyp nutzt noch `joedwards32/cs2:latest` und `curlimages/curl:latest`).
* Ready-Signal: Der Prototyp-Shim meldet `Ready`, sobald TCP 27015 Verbindungen annimmt. Der Sidecar (M9) prüft stattdessen per RCON-Login und `status`, dass die Map geladen ist.

Sidecar:

* Agones-SDK: `Health`-Pings, `Ready`, sobald der Server per RCON antwortet und die Map geladen ist.
* Liest das RCON-Passwort und hinterlegt es über den internen Endpunkt `POST /internal/v1/rcon-password` (Abschnitt 7) im Secret `<gameserver>-rcon`.
* Kein Wissen über TMT2 oder Matches.

Umsetzung im Fleet (M5; `token-claim` mit M8; RCON-Passwort über den internen Endpunkt statt der PoC-Annotation, Abschnitt 19):

* Pod: uid/gid/`fsGroup` 1000, `runAsNonRoot`, Seccomp `RuntimeDefault`, `fsGroupChangePolicy: OnRootMismatch`. Kein eigener ServiceAccount: Agones setzt dann seinen SDK-ServiceAccount und blendet das Token im Container `cs2` aus; die Spawnpoint-Container blenden es mit einem leeren `emptyDir` über `/var/run/secrets/kubernetes.io/serviceaccount` ebenfalls aus. Der Pod braucht kein RBAC. Volume `spawnpoint-token` (projiziertes ServiceAccount-Token, Audience `spawnpoint-internal`, `expirationSeconds: 600`) unter `/var/run/secrets/spawnpoint/token`, nur in `token-claim` und `sidecar` eingehängt, nie in `cs2`.
* Volumes: `cs2-data` (Klon, Abschnitt 6.2), `entry` (ConfigMap `spawnpoint-cs2-entry`, Modus 0555), `shared` (`emptyDir`, für `cs2` nur lesend).
* initContainer `rcon-init` (Spawnpoint-Image, `--role=rcon-init`): schreibt ein zufälliges RCON-Passwort (32 Hex-Zeichen) nach `/shared/rcon_password` (Modus 0600). Existiert die Datei schon (Neustart der Init-Phase), bleibt sie.
* Container `cs2`: `--cs2-image`, `entry.sh` aus der ConfigMap per `subPath`. Env: zuerst `spec.env` des Templates (nach Schlüssel sortiert), dann vom Controller: `CS2_SKIP_UPDATE=1`, `CS2_SERVER_HIBERNATE=0` (nur wenn `spec.env` es nicht setzt), `CS2_CFG_URL` aus `configBundleURL` (falls gesetzt), `CS2_PORT=27015`, `TV_PORT=27020` (fest, gleichnamige Einträge aus `spec.env` werden ersetzt, weil der Service diese Ports hat) und `SPAWNPOINT_SHARED_DIR=/shared`. Requests gleich Limits aus `spec.resources`.
* `entry.sh`-Patch: Ist `SPAWNPOINT_SHARED_DIR` gesetzt, liest das Skript vor allem anderen `CS2_RCONPW` aus `rcon_password` und wartet, bis `public_ip` existiert (Meldung alle 30 s, ohne eigene Frist). Danach setzt der bestehende Patch `+net_public_adr <ip>` über `CS2_ADDITIONAL_ARGS`. Ohne die Variable (Test-Pod der Verifikation) ändert sich nichts.
* Container `sidecar` (Spawnpoint-Image, `--role=sidecar`, Requests gleich Limits 100m/64Mi): verbindet sich mit dem Agones-SDK (`agones.dev/agones/sdks/go` 1.61.0, Wiederholung bis es antwortet) und sendet ab dann alle 5 s `Health`. Er fragt per SDK `GameServer()` alle 2 s nach der Annotation `spawnpoint.sxcs.de/public-address` (vom Controller, Abschnitt 6.2) und schreibt die IP nach `/shared/public_ip`; auf die IP wartet er ohne Frist (Pool erschöpft: `PoolExhausted` am Template). Danach meldet er sich per RCON mit dem Passwort aus `rcon_password` auf `127.0.0.1:27015` an und führt `status` aus, bis eine nicht leere Antwort kommt (CS2 nimmt RCON erst nach dem Laden der Map an). Dann hinterlegt er das Passwort per `POST <--internal-api-url>/internal/v1/rcon-password` (Abschnitt 7; Body mit dem GameServer-Namen aus `GameServer()`, Bearer-Token aus `--internal-token-file`, für jeden Versuch frisch gelesen; Timeout 30 s pro Versuch, Backoff 1 s verdoppelnd bis 30 s, `Retry-After` wird beachtet, ohne eigene Frist). 409 oder 400 sind endgültig: Der Sidecar endet ohne `Ready`, stellt die `Health`-Pings ein und der Fleet ersetzt den GameServer. Erst nach 200 setzt er per SDK `SetAnnotation` die Annotation **`agones.dev/sdk-public-address`** (`<ip>:27015`, kein Geheimnis) und ruft `Ready()`. Das Passwort steht nie in einer Annotation. Antwortet RCON nicht innerhalb von `--ready-timeout` (Default 10m) nach Eintreffen der IP, oder lehnt der Server das Passwort dreimal ab, stellt er die `Health`-Pings ein; Agones markiert den GameServer dann `Unhealthy` und der Fleet ersetzt ihn. Passwort und SDK-Antworten erscheinen nie im Log.
* **Migration (Annotation zu Secret):** Bis zu diesem Release setzte der Sidecar das Passwort als Annotation `agones.dev/sdk-rcon-password` (PoC, lesbar für alle mit Leserecht auf GameServer in `cs2`). Der Lease-Reconciler las sie ein Release lang ersatzweise, wenn das Secret fehlte; dieser Rückfall ist entfernt, die Annotation wird ignoriert. Ein GameServer ohne Secret `<gameserver>-rcon` (auch einer, der nur die Annotation trägt) führt nach `serverDataTimeout` zu `Failed` mit Reason `ServerNotReady`. Vor dem Update darf kein allokierter GameServer mehr auf die Annotation angewiesen sein (Prüfung in `docs/deployment.md`). Die Status-Oberfläche verwirft die Annotation weiterhin (Defense in Depth, alte allokierte Server tragen sie bis zu ihrem Ende). Bereits allokierte alte Server behalten ihr Credentials-Secret.
* Rolle `fake-cs2` im Fleet (`--fleet-fake-server`, nur Tests und kind): liest das Passwort mit `--rcon-password-file` aus `/shared/rcon_password` und beantwortet zusätzlich `status` (Map-Zeile mit `de_dust2`).
* **`token-claim` (M8)**, nur bei wirksamem `steamToken: required` (Template, sonst `--steam-token`): initContainer vor `rcon-init` (Spawnpoint-Image, `--role=token-claim`, Requests gleich Limits 100m/64Mi, Standard-Token per leerem `emptyDir` ausgeblendet). Volume `spawnpoint-token` (siehe oben, mit dem Sidecar geteilt) unter `/var/run/secrets/spawnpoint/token`; `cs2` sieht es nicht. Der Pod behält den ServiceAccount, den Agones setzt (`agones-sdk`). Env `SPAWNPOINT_GAMESERVER` per Downward API (`metadata.name`, gleich dem GameServer-Namen). Der Container ruft `POST <--internal-api-url>/internal/v1/tokens/claim` (Timeout 30 s pro Versuch) mit dem jeweils frisch gelesenen Token, wiederholt mit Backoff (1 s, verdoppelnd, höchstens 30 s, `Retry-After` wird beachtet) ohne eigene Frist und schreibt das Token nach `/shared/srcds_token` (Modus 0600). Existiert die Datei schon (Neustart der Init-Phase), endet er sofort. Log je Versuch mit Status und Problem-Typ, nie mit Token.
* `entry.sh`-Patch (M8): Ist `/shared/srcds_token` vorhanden, exportiert das Skript daraus `SRCDS_TOKEN` (vor `pre.sh`, der bestehende Aufruf setzt `+sv_setsteamaccount`). Mit `SPAWNPOINT_STEAM_TOKEN=required` (vom Controller gesetzt) bricht es ohne Token-Datei mit Fehler ab. Neben dem Skript ändert sich der Fleet-Hash, Fleets rollen beim Update einmal durch.
* `fake-cs2` bekommt mit `steamToken: required` `--steam-token-file=/shared/srcds_token`, startet ohne Token nicht und antwortet auf `version` zusätzlich mit `SteamTokenSHA256: <hex>`. So prüft `make kind-token-smoke`, dass genau das Token des zugewiesenen Accounts im Server ankam, ohne es zu loggen.
* **Pull-Secrets (M8):** Das Spawnpoint-Image liegt in einer privaten Registry. `--image-pull-secrets` (Rolle `controller`, kommagetrennte Secret-Namen im Spiel-Namespace, Default leer; das Chart reicht seine `imagePullSecrets` durch, das Secret muss deshalb im Release- und im Spiel-Namespace unter demselben Namen liegen) setzt `imagePullSecrets` am Verifikations-Pod und im Pod-Template des Fleets (geht in den Fleet-Hash ein, eine Änderung rollt die `Ready`-Server).
* Guaranteed QoS gilt für den ganzen Pod nur, wenn auch der Agones-SDK-Sidecar Requests gleich Limits hat. Das ist Helm-Konfiguration von Agones (`agones.image.sdk.cpuRequest/cpuLimit/memoryRequest/memoryLimit`), nicht Teil von Spawnpoint (offen, Abschnitt 19).

TMT2 steuert den Server per RCON und registriert selbst seine Log-Adresse (`logaddress\_add\_http`). Spawnpoint muss nur sicherstellen, dass TMT2 den Pod erreicht und der Pod TMT2 erreicht.

## 10\. Scheduling und Hardware

* kubelet `cpu-manager-policy=static` mit `full-pcpus-only=true`, auf Dual-Socket-Nodes `topology-manager-policy=single-numa-node`.
* Guaranteed QoS, ganzzahlige CPU-Requests gleich Limits, keine Bruchteil-Limits (CFS-Throttling verursacht Tick-Jitter).
* Ist-Stand: ein dedizierter Node `rke2-agent-gs-1` (VM auf pve-node-107-13, CPU-Typ `host`, 14 vCPU, 12,5 CPU allokierbar, ca. 23 GiB), Label `sxcs.de/workload=gameserver`, Taint `sxcs.de/workload=gameserver:NoSchedule`. Bei 2 CPU pro Server passen dort etwa 6 Server. Die Prototyp-Pods laufen noch `Burstable` (1 CPU Request, kein CPU-Limit), cpu-manager `static` ist noch nicht aktiv.
* Gemessen 05.10.2026 (`cs2-dev`, CS2 1.41.8.8): ein Server mit geladener Map braucht im Leerlauf 0,07 CPU, mit 9 spielenden Bots 0,14 CPU (Spitze 0,18) und rund 850 MiB, ohne CFS-Throttling. 2 CPU / 4Gi pro Server sind damit großzügig; ob 1 CPU / 2Gi für Matches mit echten Spielern reicht (doppelte Serverzahl pro Node), ist vor der LAN mit echten Spielern zu messen (`docs/lan-runbook.md` 1.2a).
* Später, bei mehreren Node-Klassen, zusätzliches Node-Label `spawnpoint.sxcs.de/cpu-class`:

  * `fast`: Ryzen 7 3800X (pve-node-107-13)
  * `standard`: Xeon E5-2650 v2
  * Westmere/Nehalem-Nodes (X5650, X5690, E5520) nicht für CS2 einplanen. Vorher prüfen, ob die CS2-Server-Binary dort überhaupt startet (fehlendes AVX).
* Falls RKE2-Nodes VMs auf Proxmox sind: CPU-Typ `host` und vCPU-Pinning (`affinity`) in PVE.
* Hinweis: Das Inventar-Skript gibt bei den Xeons Threads statt Kerne pro Socket aus.

## 11\. Integration mit Konventix

* Interface `ServerProvider` in GameOps: `acquire(spec): Lease`, `release(lease)`, `status(lease)`. Reservierung später als optionale zweite Fähigkeit (damit ein Pelican-Treiber das Basis-Interface weiter erfüllt).
* `SpawnpointDriver`: PHP-Client aus der OpenAPI-Spec generiert (Tag `api-v0.2.0`), Contract-Tests gegen die Spec, Entwicklung gegen einen Prism-Mock. Leitfaden: `docs/konventix-integration.md`.
* Konventix ruft `http://spawnpoint-api.cs2.svc.cluster.local` mit einem Authentik-Token mit den Scopes `spawnpoint:leases` und `spawnpoint:credentials` auf (Abschnitt 7).
* Resync nach Ausfall: `GET /v1/leases?label=konventix.match-id=<id>` (oder ohne Filter) gegen den eigenen Stand abgleichen.
* Idempotency-Key = Konventix-`match\_id`.
* `lease.ready` entspricht dem GameOps-Event `ServerAssigned`.
* Ablauf: `acquire` → `lease.ready` → Credentials holen → `MatchHandler` legt Match in TMT2 an (`gameServer.ip/port/rconPassword`, `tmtLogAddress` aus Sicht des Pods) → bei `MATCH\_END` von TMT2 `release`.
* Spawnpoint kennt TMT2 nicht.
* TMT2 läuft in eigenen Namespaces (Rancher-Projekt TMT2, 05.10.2026): `tmt2` (Fleet-Bundle `apps/tmt2`, Ingress `tmt.cloud.sxcs.de`, `TMT\_LOG\_ADDRESS` `http://tmt2.tmt2.svc.cluster.local:8080`) und `tmt2-dev` (`apps/tmt2-dev`, `tmt-dev.cloud.sxcs.de`, `tmt2.tmt2-dev`). Ingress jeweils nur 10/8.

## 12\. Sicherheit

* API nur mit gültigem OIDC-Token (Authentik als einziger Aussteller, Client-Credentials für Konventix), lokal per gecachter JWKS geprüft. Autorisierung über Scopes `spawnpoint:leases`, `spawnpoint:credentials`, `spawnpoint:builds` (Abschnitt 7); fehlender Scope 403 `insufficient-scope`.
* Webhooks HMAC-signiert, Secret in OpenBAO (Pfad mit Konventix abzustimmen).
* Credentials nur über `/credentials`, jeder Abruf wird geloggt.
* Steam-Web-API-Key nur in Vault und nur im Controller. Pods sehen ausschließlich ihr eigenes GSLT (Claim nur für den eigenen Pod, geprüft per `TokenReview`, Abschnitt 7).
* RCON-Passwörter stehen nur in Secrets (`<gameserver>-rcon` vom internen Endpunkt, `<lease>-credentials` vom Lease-Reconciler), nie in Annotationen, Status, Events oder Logs. Ein Pod kann nur das Passwort seines eigenen GameServers hinterlegen und es nie ändern (Abschnitt 7).
* Einzige clusterweite Berechtigung der API: `tokenreviews` create (Abschnitt 7). Der interne Port (`--internal-bind-address`) ist per NetworkPolicy nur aus dem Spiel-Namespace (`cs2`) erreichbar.
* Secrets nach Namespace getrennt: Die Secrets, die Spawnpoint liest (`spawnpoint-steam` mit dem Steam-Web-API-Key, `spawnpoint-webhook` mit dem HMAC-Secret, das Pull-Secret), liegen im Release-Namespace `spawnpoint` (ESO-Identität und ClusterSecretStore dieses Namespaces). Im Spiel-Namespace liegen nur die Secrets, die Spawnpoint erzeugt (Lease-Credentials, GSLT-Token-Secrets, Verifikations-Passwort) und eine Kopie des Pull-Secrets für die Gameserver- und Verifikations-Pods. Wer nur Rechte im Spiel-Namespace hat (Rancher-Projekt „Gameservers“, das Dev-Kubeconfig `spawnpoint-dev` in `cs2-dev`), kommt weder an den Steam-Key noch an das Webhook-Secret.
* Eigenes Steam-Konto des Vereins, nicht persönlich: nicht eingeschränkt, Telefonnummer hinterlegt, CS2 in der Bibliothek. Wird ein Server-Account gebannt, kann der Spielzugang des Kontos eingeschränkt werden, deshalb die Trennung vom persönlichen Konto.
* NetworkPolicies: Das Chart legt sie nur im Release-Namespace an, für Spawnpoints eigene Pods und nur für Ingress (Egress offen: Kubernetes-API, Steam, Konventix-Webhook, Authentik haben keine feste Adresse). Im Spiel-Namespace `cs2` gibt es derzeit keine (TMT2 → CS2-Pods RCON und TCP Game-Port, CS2-Pods → TMT2 HTTP 8080). API-Port `http` über den `Service` nur aus dem Namespace `konventix` (und `/metrics` aus `victoria-metrics`), interner Port nur aus dem Spiel-Namespace; über den internen Ingress (nur `/v1`, Whitelist 10.0.0.0/8) nur von den Pods des internen ingress-nginx (`kube-system`, `app.kubernetes.io/name=rke2-ingress-nginx`); Authentifizierung in beiden Fällen per Authentik-JWT. Die Status-Oberfläche (13.1) ist ebenfalls nur über den internen Ingress erreichbar und hat keinen eigenen Login.
* RBAC des Controllers minimal (eigene CRDs, Agones-Ressourcen, Jobs, VolumeSnapshots, PVCs und Secrets nur im Spiel-Namespace; im Release-Namespace nur seine Leader-Election-Lease und Events dazu).
* Agentic Coding: Agent arbeitet gegen kind oder einen Dev-Namespace mit eng begrenztem kubeconfig, nie gegen den produktiven Cluster.

## 13\. Beobachtbarkeit

Metriken (zusätzlich zu controller-runtime). Gauges zählt der Controller bei jedem Scrape aus dem Cache (kein Zustand im Speicher); Build-IDs sind der Wert, kein Label, damit ein neuer Build keine neue Serie erzeugt:

* `spawnpoint\_leases{phase,template}`
* `spawnpoint\_allocation\_duration\_seconds{template}` (Histogramm, Lease angelegt bis `Ready`)
* `spawnpoint\_ready\_servers{template}`, `spawnpoint\_allocated\_servers{template}` (aus `status.readyReplicas`/`allocatedReplicas`), `spawnpoint\_template\_buffer\_size{template}` (`spec.bufferSize`)
* `spawnpoint\_build\_installed{template,game,policy}` (Steam-Build-ID von `status.activeBuild`, 0 ohne aktiven Build) und `spawnpoint\_build\_latest{game}` (höchste Build-ID aller GameBuilds des Spiels, gleich welche Phase)
* `spawnpoint\_builds{game,phase}`
* `spawnpoint\_builds\_deleted\_total{game,phase}` (Counter, von der Retention gelöschte GameBuilds samt Snapshot, Abschnitt 8)
* `spawnpoint\_template\_max\_servers{template}` (`maxReplicas` des FleetAutoscalers: `--fleet-max-replicas`, mindestens `bufferSize` und `minReplicas`; Kapazitätsgrenze des Templates), `spawnpoint\_template\_min\_replicas{template}` (`spec.minReplicas`)
* `spawnpoint\_build\_duration\_seconds{phase}` (Histogramm; `Downloading`, `Snapshotting`, `Verifying` beim Verlassen der Phase, einmal pro Übergang über den erfolgreichen Status-Patch; `Total` vom Job-Start bis `Verified`)
* `spawnpoint\_webhook\_failures\_total{kind,result}` (`kind` `lease`/`build`, `result` `retry` pro gescheitertem Versuch, `gave_up` pro aufgegebenem Event; M7)
* `spawnpoint\_api\_requests\_total{operation,code}`, `spawnpoint\_api\_request\_duration\_seconds{operation}` (Rolle `api`, M7)
* `spawnpoint\_steam\_accounts{phase}`
* `spawnpoint\_steam\_api\_errors\_total{method}` (nur Token-Pool, `IGameServersService`)
* `spawnpoint\_version\_watcher\_last\_success\_timestamp\_seconds` (letzter erfolgreicher Lauf des Versionswächters aus der ConfigMap `spawnpoint-version-watcher`, 0 wenn er nie lief; Abschnitt 6.4)
* `spawnpoint\_template\_build\_up\_to\_date{template,build}` (1/0 aus der Condition `UpToDate` des aktiven Builds, fehlt solange ungeprüft; Abschnitt 6.4)

Auslieferung per Helm-Chart wie bei Konventix (`monitoring.enabled`, Standard aus; Details, Runbooks und LogsQL in `docs/operations.md`):

* Alle Monitoring-Objekte liegen im Release-Namespace; Spawnpoints eigene Metriken tragen dessen Namen als `namespace` (Scrape-Ziel), die Pod-Metriken und Logs der Gameserver, Build-Jobs und Verifikations-Pods den Spiel-Namespace.
* `VMServiceScrape` für Controller (Service `spawnpoint-controller-metrics`, HTTP) und API (Port `http`, `/metrics`), Labels `job=spawnpoint-controller`/`spawnpoint-api`. Jede Replik ist ein eigenes Ziel; Standby-Repliken des Controllers melden dieselben Gauges, deshalb aggregieren Regeln Gauges mit `max`, Counter mit `sum`.
* `VMRule` `spawnpoint`, jede Regel mit `team: spawnpoint`, `severity` (`warning`/`critical`) und `namespace` (Release-Namespace). Ohne eigene Route im Alertmanager landen sie beim Default-Empfänger.
* `GrafanaDashboard`s (Ordner `Spawnpoint`, `instanceSelector` `dashboards: grafana`, Datasource-UIDs `VictoriaMetrics`/`VictoriaLogs` als Variablen-Default): Übersicht, Logs (LogsQL), Gameserver (cAdvisor; Agones wird im Cluster nicht gescrapt, Ready/Allocated kommen aus Spawnpoint). Zwei Namespace-Variablen: `namespace` (Release-Namespace, Spawnpoints Metriken und Pods) und `game_namespace` (Spiel-Namespace, Gameserver-, Build- und Verifikations-Pods). Feste UIDs: nur ein Release pro Grafana installiert sie (`spawnpoint`).

Alerts (Schwellen als Chart-Werte): Controller bzw. API nicht erreichbar (`absent(up == 1)`), Reconcile-Fehler, 5xx-Anteil der API, keine Ready-Server bei `bufferSize > 0`, Lease in `Failed`, langsame Allokation, Build-Abweichung (`installed < latest`) länger als `buildDriftFor` (Standard 60 Minuten), GameBuild `Failed`, Basis-PVC zu mehr als 80 % belegt (`SpawnpointGoldenPVCFull`, aus `kubelet\_volume\_stats\_used\_bytes`/`\_capacity\_bytes` des Basis-PVC im Spiel-Namespace; der Kubelet meldet sie nur, solange ein Build-Job das PVC mountet, die Regel nimmt deshalb den letzten Wert der letzten 7 Tage), kein freier Steam-Account, Steam-Accounts `Failed`, Fehler der Steam API, Webhook-Fehler und aufgegebene Webhooks, Versionswächter seit `versionWatcherStaleAfter` (Standard 30 Minuten) ohne erfolgreichen Lauf oder nie gelaufen (`SpawnpointVersionWatcherStale`), aktiver Build eines Templates länger als `buildOutdatedFor` (Standard 30 Minuten) von Steam abgelehnt (`SpawnpointTemplateBuildOutdated`). Das Übersichts-Dashboard zeigt beides als Kachel.

Logs: Alle Rollen und alle Container, die der Controller anlegt (`verifier`, `fake-cs2`, `rcon-init`, `token-claim`, `sidecar`), schreiben JSON (zap) nach stdout; der Controller reicht seine `--zap-*`-Flags an sie weiter. Felder `ts`, `level`, `logger`, `msg`, `error` plus die Schlüssel der Zeile. Audit-Zeilen (Logger `audit`): `Credentials requested`, `Token claimed`/`Token claim rejected`/`Token claim failed` und `RCON password stored`/`RCON password rejected`, nie mit Passwort, GSLT oder Key.

### 13.1 Status-Oberfläche

Eine kleine, nur lesende Weboberfläche (Rolle `ui`, `--role=ui`) zeigt dem Orga-Team an der LAN-Theke und auf dem Handy, ob Spawnpoint gesund ist. Sie ersetzt keine Metriken und Dashboards, funktioniert aber auch, wenn das Monitoring ausfällt, weil sie ihre Ampel nur aus Cluster-Objekten ableitet.

* **Seiten:** Übersicht (Ampel plus Zähler), Server (GameServer mit Zustand, öffentlicher Adresse, Build, Lease und Lease-Labels wie `konventix.match-id`, Alter, Node), Leases (ID, Phase, Template, Endpoint, Labels, `allocatedAt`, Countdown bis `expiresAt`, `notifiedPhase`; Filter `?phase=` mit Phase oder `active`), Builds (Phasen, `reportedVersion`, Zeiten, welches Template welchen Build nutzt) und Steam-Pool (Account, Phase, `assignedTo`). Dazu `GET /api/ui/summary` als JSON (intern, nicht Teil des API-Vertrags) für LAN-Statusbildschirme.
* **Ampel** (schlechtester Einzelwert gewinnt): Rot, wenn die Leader-Lease des Controllers fehlt oder nicht erneuert wird, kein api-Pod bereit ist, kein Template mit Puffer (`bufferSize > 0`) einen Ready-Server hat oder ein Template `PoolExhausted` meldet. Gelb, wenn nur ein Teil der api-Pods bereit ist, einzelne Templates mit Puffer keinen Ready-Server haben, der Steam-Pool Accounts hat, aber keinen freien (oder einen `Failed`), ein Template mit `buildPolicy: auto` nicht den neuesten `Verified`-Build fährt, ein Template keinen aktiven Build hat, der neueste Build `Failed` ist, in der letzten Stunde ein `WebhookGaveUp`-Event auftrat, mindestens 90 % des MetalLB-Pools belegt sind, der Versionswächter seit `--ui-version-watcher-stale-after` (30 Minuten) keinen erfolgreichen Lauf hatte oder nie lief („kein Updater läuft“) oder Steam den aktiven Build eines Templates ablehnt (verlangte gegenüber ausgelieferter Version). Die letzten beiden erscheinen zusätzlich als Banner auf jeder Seite. Ein laufender Build ist kein Fehler.
* **Technik:** Server-seitig gerenderte Go-Templates mit eingebetteten Assets (`go:embed`), kein JS-Framework, keine externen Fonts oder CDNs (funktioniert offline im LAN), helles und dunkles Schema per `prefers-color-scheme`. Ein kleines Skript lädt die Seite alle 10 s neu (`--ui-refresh`) und zählt Countdowns sekündlich herunter; ohne JavaScript greift ein Meta-Refresh. Zeiten stehen in `Europe/Berlin` (`--ui-timezone`, serverseitig), relative Angaben („in 1h 20m“) rechnet das Skript gegen die Serveruhr.
* **Sicherheit:** Nur `GET`/`HEAD` (sonst 405), kein Login in der Anwendung. Schutz durch den internen Ingress (Klasse `nginx`, Whitelist 10.0.0.0/8) und eine NetworkPolicy, die nur die Pods des internen ingress-nginx zulässt. Header: CSP `default-src 'self'` ohne `unsafe-inline`, `X-Frame-Options: DENY`, `Referrer-Policy: no-referrer`, `X-Content-Type-Options: nosniff`. Eigene Roles aus den Markern in `internal/ui/rbac.go`, nur `get`/`list`/`watch`: `spawnpoint-ui` im Spiel-Namespace auf die vier CRDs, GameServer, Fleets, Services, Events (`events.k8s.io`) und nur die ConfigMap `spawnpoint-version-watcher` (per Name), `spawnpoint-ui-release` im Release-Namespace auf Leases (`coordination.k8s.io`) und Deployments (der Cache beobachtet dort nur die Leader-Lease und das api-Deployment per Name), **keine Secrets**. Der Cache verwirft die Annotation `agones.dev/sdk-rcon-password` (nur noch an allokierten GameServern älterer Sidecars, Abschnitt 9) und die Pod-Templates, bevor er Objekte speichert; Tokens, Credentials und RCON-Passwörter erscheinen nie. Authentik-Forward-Auth lässt sich später per Ingress-Annotationen ergänzen (`docs/ui.md`).
* **Deployment:** Chart-Werte `ui.*` (`ui.enabled` Default aus, dev an), Pod im Release-Namespace, `--namespace` ist der Spiel-Namespace, Host `spawnpoint.cloud.sxcs.de` bzw. `spawnpoint-dev.cloud.sxcs.de`; der interne DNS-Resolver braucht den Eintrag auf 10.97.142.200 wie bei TMT2.

## 14\. Meilensteine

Das Update ist das größte Risiko und kommt deshalb vor der Lease-API.

|#|Inhalt|Ergebnis|
|-|-|-|
**Stand 06.10.2026:** M0–M10 umgesetzt und auf dem echten Cluster in Betrieb (Release `0.1.0-rc.8`, Vertrag `api-v0.2.3`): Entwicklung in `spawnpoint-dev`/`cs2-dev`, Produktion in `spawnpoint`/`cs2` (noch ohne Template). M10 (Konventix-Treiber) ist auf Konventix-Seite gebaut; ein erster Test-Match lief am 05.10.2026 Ende-zu-Ende (Lease → TMT2-Match → `live`). Zusätzlich erledigt: Build- und Snapshot-Retention, RCON-Passwort über den internen Endpunkt, Namespaces und Rancher-Projekte, Monitoring (Alerts, Dashboards), Status-Oberfläche, API über internen Ingress, Steam-Ausfall-Test (Serverseite), Lastmessung mit Bots, CI-e2e auf kind. Offen vor der LAN: Test mit echten Spielern (Client-Beitritt ohne Steam, Last mit 10 Spielern, Valve-Update während des Spiels), Kapazität (ein Gameserver-Node = 5 Server), Produktions-Template, Webhook-URL von Konventix.

|M0|Repo, `kubebuilder init`, CI mit `make test`, kind-Setup mit Agones, CLAUDE.md|Grüne Pipeline mit leerem Projekt|
|M1|Manuell: Fleet mit generic ephemeral volume aus VolumeSnapshot|Bestätigter Klon-Mechanismus, gemessene Klon-Dauer. **Erledigt im Prototyp** (`../prototype/`), ca. 25 s bis `Ready`|
|M2|Manuell: Update durchspielen (Job, Snapshot, Fleet patchen)|Verhalten von `RollingUpdate` bei `Allocated`-Servern bestätigt. **Erledigt 05.10.2026:** Vollinstallation 520 s, Snapshot 3 s, Fleet-Patch bis neuer Server `Ready` rund 40 s. Der `Allocated`-Server blieb auf dem alten Snapshot, der `Ready`-Server wurde sofort ersetzt. Delta-Update anonym nicht möglich (Abschnitt 8)|
|M3|`GameBuild`-CRD, Build-Controller, Versionswächter|Automatischer Build bis `Snapshotting`|
|M4|Verifikation per Test-Pod (RCON `version`, bei CS2 `status`)|`Verified`/`Failed` zuverlässig|
|M5|`ServerTemplate`-CRD und Template-Reconciler (Fleet, buildPolicy)|Fleet folgt dem aktiven Build. Vorgezogen aus M9 als PoC: Sidecar (SDK, RCON-`status`, `Ready`), RCON-Passwort per initContainer, Service pro GameServer (Abschnitte 6.2, 9). `make kind-template-smoke` prüft Fleet, `Ready` per Sidecar, MetalLB-IP und Rollout auf einen neuen Build|
|M6|`ServerLease`-CRD und Lease-Reconciler (Allokation, TTL, Release)|Leases über `kubectl` nutzbar. `make kind-lease-smoke` prüft echte `GameServerAllocation`, Endpoint (MetalLB-IP), RCON-Login mit dem Credentials-Secret, Renew, Release, Ablauf und Aufbewahrung|
|M7|API-Fassade, Auth, Webhooks, SSE|Lease über REST anfordern. `make kind-api-smoke` prüft Controller und Rolle `api` lokal gegen kind mit Fake-Issuer und Webhook-Empfänger (Signaturprüfung, erste Zustellung scheitert absichtlich): `build.verified` → Template → `POST /v1/leases` → Webhook `lease.ready` → Credentials → Renew → Liste → `DELETE` → `lease.released`, dieselben Event-IDs im SSE-Stream|
|M8|`SteamServerAccount`-CRD, Token-Pool-Reconciler, interner Claim-Endpunkt, initContainer|Jeder Server startet mit eigenem, automatisch erzeugtem GSLT. `make kind-token-smoke` prüft mit einer Fake-Steam-API (lokal, nur dev) und der Rolle `api` im Cluster: Pool wächst auf das Ziel, GameServer `Ready` mit geclaimtem Token (Hash im `fake-cs2`), Löschen des GameServers gibt den Account frei|
|M9|Sidecar (SDK, RCON-Check, Credentials)|Server meldet `Ready` erst, wenn er spielbar ist|
|M10|`SpawnpointDriver` in Konventix|Ende-zu-Ende: Match → Lease → TMT2|

Bis M8 laufen Test-Server mit einem manuell erzeugten GSLT, oder ohne Token, falls der LAN-Betrieb das zulässt. Der Verifikations-Pod (M4) startet immer ohne Token im LAN-Modus (`CS2_LAN=1`).

Später: Reservierungen, Snapshot-Retention, Freigabe-Button in Konventix, Placement.

Messwerte, die der PoC liefern soll:

* Dauer Delta-Update, Snapshot-Erzeugung, Klon pro Server, bis Fleet wieder vollständig `Ready`
* Verhalten laufender Matches beim Rollout
* Verhalten eines aktuellen Clients bei Server mit altem Build (Simulation über steamcmd `download\_depot` mit älterer Manifest-ID)

## 15\. Teststrategie

* **envtest** für alle Reconciler.
* **Table-Tests** für den Lease-Zustandsautomaten: Idempotenz, TTL-Ablauf, Renew, Doppelvergabe, Neustart während `Allocating`.
* **Fake-Client** für Agones-Allocation und Ceph-Snapshots in Unit-Tests.
* **Fake Steam API** (HTTP-Testserver) für den Token-Pool: Erzeugen, Ablauf, Reset, Löschen, Fehlerantworten.
* **Table-Tests für die Token-Zuweisung:** parallele Claims, Freigabe bei GameServer-Löschung, nie zwei Server mit demselben Token.
* **E2E auf kind** mit installiertem Agones. Ceph wird in kind durch einen CSI-Treiber mit Snapshot-Support ersetzt (z. B. csi-hostpath), echte Ceph-Tests im Dev-Namespace des RKE2-Clusters.
* `make test` ist Pflicht vor jedem Commit. Der Agent meldet erst Erfolg, wenn die Tests grün sind.

## 16\. Harte Regeln für den Agenten (Basis für CLAUDE.md)

1. Spec zuerst: Änderungen an CRDs oder API erst in diesem Dokument bzw. der OpenAPI-Spec, dann Code.
2. Nach Änderungen an API-Typen immer `make manifests generate`. Generierte Dateien nie von Hand ändern.
3. Reconcile ist idempotent. Zweimal hintereinander ausgeführt ergibt keinen Unterschied.
4. Kein Zustand im Speicher. Alles, was überleben muss, steht im CR-Status.
5. Status nur über die Status-Subresource, Konflikte per Patch oder Retry behandeln.
6. Warten per `RequeueAfter`, nie per `sleep`. TTL über `status.expiresAt`, nie über Timer.
7. Aufräumen über Finalizer, Kind-Ressourcen mit OwnerReferences.
8. RBAC-Marker minimal halten.
9. Agones- und kubebuilder-API nach der gepinnten Version und den mitgelieferten CRD-YAMLs nutzen, nicht aus dem Gedächtnis.
10. Keine Credentials in Logs, Events oder Status-Feldern.
11. Nur gegen kind oder den Dev-Namespace arbeiten.
12. Der Steam-Web-API-Key verlässt nie den Controller. GSLTs nie in Logs, Status oder Events.

## 17\. Review-Checkliste (manuell)

* \[ ] Läuft der Reconciler zweimal ohne Nebenwirkung?
* \[ ] Räumt der Finalizer den GameServer und das Secret auf?
* \[ ] Übersteht eine Allokation einen Controller-Neustart ohne Doppelvergabe?
* \[ ] Ist Leader-Election aktiv?
* \[ ] Sind RBAC-Rechte minimal?
* \[ ] Erscheinen Credentials irgendwo in Logs oder Events?
* \[ ] Kann ein GSLT zwei laufenden GameServern gleichzeitig zugeordnet werden?
* \[ ] Werden Webhooks nach einem Fehler erneut zugestellt (`notifiedPhase`)?
* \[ ] Stimmen OpenAPI-Spec und Implementierung überein (Contract-Test)?

## 18\. Entscheidungen

|Entscheidung|Begründung|
|-|-|
|Agones als Basis|GameServer-/Fleet-CRDs und Allocation-API als saubere Schnittstelle für spätere Erweiterung, auch wenn für LAN-Größe überdimensioniert|
|Eigener Dienst Spawnpoint statt direktem Agones-Zugriff aus Konventix|Konventix soll einen Provider bedienen wie bei einem Hyperscaler. Agones bleibt austauschbares Detail|
|Name Spawnpoint|Beschreibt die Aufgabe, enthält weder Agones noch CS2|
|Go und kubebuilder|Agones ist in Go geschrieben (Clientset, SDK), Standard-Tooling für Controller|
|CRDs statt reiner API mit Labels|Reconciliation, TTL-GC und Debugbarkeit über `kubectl`. Günstigere Label-Variante bleibt Rückfalloption|
|Lease-Semantik|Passt für Agones und Pelican, hängende Server räumt Spawnpoint auf|
|Keine Mandantenfähigkeit|Nur SXLAN-intern|
|Updater im PoC|Größtes technisches Risiko, muss früh bewiesen werden|
|GSLTs per Steam Web API|Ein Key statt manuell gepflegter Tokens. Pool mit Wiederverwendung, weil die Server Einweg sind und Valve höchstens 1000 Accounts pro Konto erlaubt|
|`SteamServerAccount` als CRD|Saubere Phasen und Reconciliation statt Secrets mit Labels|
|Webhook-Zustellung über `status.notifiedPhase`|Controller-Muster statt eigener Outbox, keine Datenbank nötig|

## 19\. Offene Punkte

Erledigt (Prototyp und Cluster-Stand vom 04.10.2026):

* ~~Klon-Mechanismus~~: generic ephemeral volume mit `dataSource` auf VolumeSnapshot funktioniert im Agones-Fleet (Abschnitt 8).
* ~~API-Gruppe/Domain~~: `spawnpoint.sxcs.de`, Go-Modul `gitlab.sxcs.de/spawnpoint/spawnpoint`.
* ~~Erreichbarkeit~~: kein hostPort, ein MetalLB-`LoadBalancer`-Service pro GameServer aus dem Pool `gameserver` (10.99.142.110–150, nur von `rke2-agent-gs-1` über `eth3` angekündigt). Erreichbar aus dem Spieler-LAN (10/8). TMT2 läuft im Namespace `cs2` und erreicht die Server über dieselbe IP (Abschnitt 6.2).
* ~~Update beim Containerstart~~: `CS2\_SKIP\_UPDATE=1` über angepassten `entry.sh` (Abschnitt 9).
* ~~Versionen~~: Kubernetes 1.35.7 (RKE2), Agones 1.61.0 (Allocator-Service und Ping nicht installiert, Allokation nur über die Kubernetes-API), ceph-csi-rbd 3.17.1, Snapshot-Controller v8.5, MetalLB 0.16.1, VolumeSnapshotClass `csi-rbd-snap`.
* ~~Repo-Ort~~: `gitlab.sxcs.de/Spawnpoint/Spawnpoint`.

* ~~RCON-Passwort pro Server~~ (05.10.2026): PoC-Variante. Ein initContainer erzeugt das Passwort in ein gemeinsames `emptyDir`, der `entry.sh`-Patch liest es als `CS2\_RCONPW` (umgesetzt in M5, Abschnitt 9), der Sidecar setzte es per Agones-SDK als Annotation am GameServer, der Lease-Reconciler übernimmt es ins Credentials-Secret. Abgelöst durch den internen Endpunkt, siehe „RCON-Passwort als Annotation“.
* ~~CSTV-Port~~ (05.10.2026): `27020/UDP` kommt in den Service pro GameServer (Abschnitt 6.2).
* ~~Konventix im Cluster~~ (05.10.2026): Konventix läuft im selben Cluster (Namespace `konventix`). Die Spawnpoint-API bekommt zunächst nur einen internen `Service`, keinen Ingress; Webhooks gehen clusterintern an den Konventix-Service. Nachtrag 05.10.2026: Konventix erreicht den Service nicht, die API bekommt zusätzlich einen Ingress auf dem internen Ingress-Controller (nur `/v1`, Abschnitt 7).
* ~~Steam-Web-API-Key~~ (05.10.2026): Der Key, den Konventix bereits nutzt, wird wiederverwendet: OpenBAO `rke2/prod/workloads/konventix/social`, Feld `STEAM\_API\_KEY`. Umgesetzt (05.10.2026): ESO-Identität `eso-cs2`/Policy `rke2-eso-cs2` in `kubernetes/openbao-config` (MR !4, liest `workloads/spawnpoint/*` und `workloads/konventix/social`), ClusterSecretStore `openbao-cs2` und ExternalSecret `spawnpoint-steam` (nur Schlüssel `STEAM\_API\_KEY`) in `kubernetes/fleet-workloads` `apps/spawnpoint/`. Der Controller liest das Secret `spawnpoint-steam` (M8). Die Game-Server-Accounts entstehen damit unter dem Steam-Konto, dem dieser Key gehört; die Anforderungen aus Abschnitt 12 (nicht eingeschränkt, CS2 in der Bibliothek, Bann-Risiko) gelten für dieses Konto.
* ~~Aufräumen im Cluster~~ (05.10.2026): Secret `allocator-client.default` im Namespace `cs2` wird gelöscht (vom Betreiber).
* ~~Image-Pinning~~ (05.10.2026): `joedwards32/cs2` wird per Digest gepinnt, Ausgangspunkt ist der Digest, den der Prototyp-Fleet ausführt.
* ~~Event-IDs bei wiederverwendetem Idempotency-Key~~ (05.10.2026): `metadata.uid` geht in den Hash ein (`<Ressourcenname>/<UID>/<Phase>`, Abschnitt 7). Wiederverwendung des Keys nach vollständiger Freigabe bleibt erlaubt; gleicher Key mit anderem Body bleibt 422 (`idempotency-key-mismatch`).
* ~~Fehlende Lese-Endpunkte~~ (05.10.2026): `GET /v1/leases` (Filter `label`, `phase`, optionale Paginierung mit `limit`/`continue`) und `GET /v1/builds/{name}` (Abschnitt 7, API-Vertrag 0.2.0).
* ~~Autorisierung~~ (05.10.2026): Scopes im Authentik-JWT, `spawnpoint:leases`, `spawnpoint:credentials`, `spawnpoint:builds`, fehlender Scope 403 `insufficient-scope` (Abschnitt 7 und 12). Authentik ist einziger Aussteller, Spawnpoint prüft lokal per JWKS.
* ~~API-Erreichbarkeit~~ (05.10.2026): `http://spawnpoint-api.cs2.svc.cluster.local`, nur clusterintern; im OpenAPI-Vertrag zusätzlich ein lokaler Prism-Mock als Server.
* ~~Aufräumen beendeter Leases~~ (05.10.2026): `Expired` und `Failed` löscht der Lease-Reconciler 72 h nach `status.finishedAt` (Flag `--lease-retention`, `0` schaltet ab; Abschnitt 6.1). Bis dahin bleiben sie für Resync und Diagnose sichtbar.

* ~~UpToDateCheck~~ (05.10.2026): nicht verwendet, nur steamcmd (Abschnitt 6.4). Nachtrag 07.10.2026: weiterhin nicht als Quelle neuer Builds, aber der Controller prüft damit die ausgelieferten Builds (Condition `UpToDate`, Abschnitt 6.4), nachdem `cs2-dev` ohne Wächter unbemerkt auf 1.41.8.8 blieb.
* ~~Dev-Umgebung~~ (05.10.2026): Namespace `cs2-dev` aus `kubernetes/fleet-workloads` (`apps/cs2-dev/`) mit ServiceAccount `spawnpoint-dev` (Namespace-Admin plus Agones-, Spawnpoint- und Snapshot-Ressourcen, nur in `cs2-dev`). Agones verwaltet GameServer in `cs2` und `cs2-dev`. Tests gegen echtes CS2, Ceph und MetalLB laufen dort, `cs2` bleibt der LAN vorbehalten.
* ~~`notifiedPhase` für GameBuild~~ (05.10.2026): kommt mit M7 (Abschnitt 5.3), analog zu Leases.
* ~~Guaranteed QoS der Fleet-Pods~~ (05.10.2026): Agones läuft als Fleet-Bundle `infrastructure/agones/` aus `kubernetes/fleet-workloads` (1.61.0), SDK-Sidecar mit Requests gleich Limits (50m CPU, 64Mi).
* ~~Webhook ohne Ende~~ (05.10.2026, M7): Wiederholungen enden nach `--webhook-give-up` (Default 1 h) mit Event `WebhookGaveUp` und Metrik, damit Finalizer und Aufbewahrung nie dauerhaft blockieren (6.1, Vertrag 0.2.1).
* ~~Deployment-Ort~~ (05.10.2026): Spawnpoint (API und Controller) läuft im Namespace `cs2`, ausgerollt als OCI-Helm-Chart per HelmOp aus `kubernetes/fleet-workloads`; RBAC nur Namespace-weit. Abgelöst durch „Namespaces und Rancher-Projekte“.
* ~~Namespaces und Rancher-Projekte~~ (05.10.2026): Je Anwendung ein Rancher-Projekt mit Prod- und Dev-Namespace: **TMT2** `tmt2`/`tmt2-dev`, **Spawnpoint** `spawnpoint`/`spawnpoint-dev` (Release-Namespace: Controller, API, Status-Oberfläche, Versionswächter, Monitoring, Leader-Lease, die Secrets `spawnpoint-steam`, `spawnpoint-webhook` und das Pull-Secret), **Gameservers** `cs2`/`cs2-dev` (Spiel-Namespace: CRs, Fleets, GameServer, FleetAutoscaler, Services pro GameServer, Basis-PVC, Snapshots, Build-Jobs, Verifikations-Pods, Credentials- und Token-Secrets, ConfigMap `spawnpoint-cs2-entry`). Gründe: Wer die Gameserver sehen oder bedienen darf, bekommt damit keinen Zugriff auf Spawnpoints Secrets (Steam-Web-API-Key, Webhook-HMAC); Spawnpoints Workloads mischen sich nicht mit den von Agones verwalteten Objekten; OwnerReferences bleiben innerhalb des Spiel-Namespace (Abschnitt 5). Umsetzung: Chart-Wert `gameNamespace`, alle Rollen nehmen ihn als `--namespace`; die Roles für verwaltete Objekte liegen im Spiel-Namespace, gebunden an die ServiceAccounts im Release-Namespace; im Release-Namespace nur die Leader-Election-Role und die Role `spawnpoint-ui-release`; clusterweit weiterhin nur `tokenreviews` create der API. Konventix spricht nur REST, für Konventix ändert sich nichts (Ingress-Hosts bleiben). Migration der Dev-Installation (`cs2-dev` → `spawnpoint-dev`) und ESO-Identitäten `spawnpoint`/`spawnpoint-dev`: `docs/deployment.md`.
* ~~Snapshot-Löschung~~ (05.10.2026): unkritisch für laufende Klone (Abschnitt 8). Snapshot-Retention ist damit freigegeben und umgesetzt (Abschnitt 8 „Retention“).
* ~~Rancher-Rechte auf die CRDs~~ (05.10.2026): Das Chart rendert die ClusterRoles `spawnpoint-aggregate-view` (`get`/`list`/`watch` auf die vier CRDs, Label `rbac.authorization.k8s.io/aggregate-to-view`) und `spawnpoint-aggregate-edit` (zusätzlich `create`/`update`/`patch`/`delete`, ohne Status; `aggregate-to-edit` und `aggregate-to-admin`). Damit sehen bzw. bearbeiten Mitglieder des Rancher-Projekts „Gameservers“ mit View- bzw. Edit-Rolle die Spawnpoint-Ressourcen im Spiel-Namespace. Keine Secrets. Regeln aus Markern (`internal/rbac/view`, `internal/rbac/edit`). Clusterweit wie die CRDs, deshalb nur im Release mit `crds.install` (Chart-Wert `rbac.aggregateToDefaultRoles`, Default an).
* ~~RCON-Passwort als Annotation (PoC, M5)~~ (05.10.2026): Das Passwort war für alle mit Leserecht auf GameServer in `cs2` lesbar (Rancher-Projekt „Gameservers“, Dev-Kubeconfig). Ersetzt durch den internen Endpunkt `POST /internal/v1/rcon-password` (Abschnitt 7): Der Sidecar hinterlegt es mit seinem pod-gebundenen ServiceAccount-Token im unveränderlichen Secret `<gameserver>-rcon` (OwnerReference auf den GameServer), der Lease-Reconciler liest es von dort (Abschnitte 6.1, 9, 12). Der Rückfall auf die Annotation ist im Folge-Release entfernt (Abschnitt 9).

Offen:

1. **Steam-Ausfall während der LAN:** Teilweise entschieden (M8): `steamToken: disabled` am Template oder `--steam-token=disabled` lässt Server ohne GSLT starten (5.1), der Pool wird vorab auf die Zielgröße angelegt (6.5), zugewiesene Tokens bleiben bis zum Löschen des GameServers gültig. Offen: Wie verhalten sich laufende und neu startende Server mit GSLT, wenn Steam nicht erreichbar ist? Neue Tokens lassen sich dann auch nicht erzeugen. Vorab testen und den Pool vor dem Event ausreichend groß anlegen. Beobachtung: Ohne GSLT startet der Prototyp-Server, verbindet sich mit Steam und aktiviert VAC („No Steam account token was specified“). Zu prüfen, ob Clients ohne GSLT verbinden können und ob der Server in der Serverliste fehlt. **Test 05.10.2026 (`cs2-dev`, NetworkPolicy ohne Internet, nur 10/8):** Ein neu startender Server mit GSLT holt sein Token weiterhin (clusterintern), lädt die Map und ist nach 21 s `Ready` wie sonst; CS2 meldet `AuthStatus: Waiting for Steam login` und läuft ohne Steam-Anmeldung weiter, RCON und Spawnpoint funktionieren. Offen bleibt nur die Client-Seite (können Spieler ohne Steam-Verbindung beitreten?), das braucht einen Test mit echtem Client. Nebenbefund: CS2 schreibt die ersten 8 Zeichen des GSLT selbst ins Log (Rest maskiert).
2. **Verhalten bei Valve-Update:** Werden bereits verbundene Spieler getrennt? Gezielt testen.
3. **Delta-Update anonym:** Scheitert mit `Access Denied` (Abschnitt 8). Seit 07.10.2026 revalidiert der Build-Job stattdessen die installierten Dateien (rund 1 GB Download statt 61 GB, Laufzeit ähnlich durch den Platten-Scan); Vollinstallation nur noch als letzter Rückfall. Optional später: Login mit dem Vereinskonto für echte Delta-Updates (spart zusätzlich den Scan).
4. **Abstimmung mit Konventix:** Webhook-URL und OpenBAO-Pfad des HMAC-Secrets, Einrichtung des Authentik-Clients (wer, welche Methode), ob Konventix ein Server-Passwort setzen will, gewünschte Labels (siehe `docs/konventix-integration.md`).
5. ~~**Deployment der Rollen (nach M7)**~~ (05.10.2026): erledigt mit dem Helm-Chart `charts/spawnpoint`, Details und Rollout in `docs/deployment.md`. Zwei Deployments aus einem Image (`controller` mit Leader-Election, `api` mit zwei Replicas und PodDisruptionBudget), Service `spawnpoint-api` (Port 80), Versionswächter als CronJob, NetworkPolicies (API nur aus `konventix`, `/metrics` nur aus `victoria-metrics`, Egress offen), Webhook-Secret als Datei aus einem vorhandenen Secret (ExternalSecret `spawnpoint-webhook` aus OpenBAO `rke2/prod/workloads/spawnpoint/webhook`), Authentik-Issuer und -Audience als Werte. RBAC nur Namespace-weit: ServiceAccount, Role und RoleBinding je Rolle; die Regeln der generierten ClusterRole `manager-role` werden im Chart zur Role `spawnpoint-controller` (`make manifests` kopiert CRDs und Regeln ins Chart, `test/chart` prüft die Gleichheit). Controller-Metriken per HTTP ohne kubebuilder-Metrics-Auth (die bräuchte clusterweites RBAC), geschützt per NetworkPolicy wie bei der API. Die CRDs rendert genau ein Release im Cluster (`crds.install`, zuerst das Dev-Release). Release: Tag `vX.Y.Z` (bzw. `-rc.N`) benennt das `sha-`-Image um und veröffentlicht danach das Chart unter `oci://registry.sxcs.de/spawnpoint/spawnpoint/charts/spawnpoint`. Erledigt dazu: Pull-Secret für die vom Controller erzeugten Pods (`--image-pull-secrets`, Abschnitt 9) und eine ESO-Identität für `cs2-dev`. Seit „Namespaces und Rancher-Projekte“ läuft das Release im Release-Namespace (`spawnpoint`, `spawnpoint-dev`), die Roles liegen im Spiel-Namespace und die CRDs rendert zuerst das Dev-Release.
6. ~~**RCON-Passwort als Annotation (PoC, M5)**~~ (05.10.2026): erledigt, siehe oben.
