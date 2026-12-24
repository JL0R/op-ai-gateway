# gateway-connect

> Teil von **OnPrem AI Gateway** (OP AI Gateway).

`gateway-connect` verbindet die Programme auf dem eigenen Rechner mit dem
Gateway: **Claude Desktop**, **Claude Code im Terminal**, **Codex** (App und
CLI), die **GitHub Copilot CLI**, **VS Code** (GitHub Copilot Chat und
Agent-Modus; Ghost Text mit der OP-AI-Gateway-Erweiterung) und die
**GitHub-Copilot-App**. Das Programm

- richtet die Verbindung ein (Gateway-Adresse, Token, Modellliste),
- schaltet zwischen Gateway und normalem Account um (Claude, OpenAI bzw.
  GitHub Copilot) und
- aktualisiert später die Modellliste.

Die Copilot App richtet es nicht selbst ein: Es gibt die Werte aus, die dort
von Hand einzutragen sind (siehe [GitHub Copilot App](#github-copilot-app)).

Es ist ein einzelnes Programm ohne Installation und ohne Python. Die
Gateway-Adresse muss nicht getippt werden: Sie steht in der Datei
`gateway-connect.json`, die das Portal zusammen mit dem Programm anbietet.

## Voraussetzungen

- Ein **API-Token** für das Gateway (Portal, Bereich „API-Tokens“). Der Token
  wird beim Einrichten abgefragt.
- Ein interaktives Terminal (die Token-Eingabe braucht den Terminal-Rohmodus;
  ohne ihn bricht das Programm ab, statt den Token sichtbar abzufragen).
- Das jeweilige Programm muss installiert sein: Claude Desktop, Claude Code
  **ab Version 2.1.242** (`claude --version`; erst ab dieser Version zeigt
  `/model` die Modellbeschreibungen), Codex, die GitHub Copilot CLI, VS Code
  mit GitHub Copilot Chat (für Ghost Text zusätzlich die
  OP-AI-Gateway-Erweiterung) oder die GitHub-Copilot-App. Findet das Programm
  ein älteres `claude` im `PATH`, richtet es trotzdem ein und warnt
  (`Claude Code 2.1.200 ist älter als 2.1.242; …`); `status` zeigt die
  gefundene Version. Unter Windows zählt dafür nur die native `claude.exe`,
  nicht der `.cmd`-Wrapper einer npm-Installation.
- Für Codex: das Gateway muss die **Responses-API** und `/v1/models` anbieten
  und eine ausreichend neue Codex-Programmdatei vorhanden sein (siehe
  [Codex-Programmdatei und Version](#codex-programmdatei-und-version)).
- Für die GitHub Copilot CLI: für den Offline-Wrapper muss `copilot` im
  `PATH` liegen (geprüft mit Version 1.0.125).
- Für VS Code: VS Code einmal gestartet (das Benutzerverzeichnis muss
  existieren; geprüft mit VS Code 1.150). Für den Extension-Modus zusätzlich
  der Befehl `code` (in VS Code über die Befehlspalette „Shell Command:
  Install 'code' command in PATH“) und ein Gateway, das die Erweiterung
  anbietet (siehe [VS Code](#vs-code-github-copilot-chat)).

## Herunterladen

Im Portal unter **API-Tokens → Anwendungen anbinden** gibt es das Programm für
macOS, Windows und Linux (jeweils `amd64` und `arm64`) sowie die Datei
`gateway-connect.json`. Das Portal erkennt das Betriebssystem und wählt die
passende Variante vor.

**Empfohlen: der Terminal-Befehl.** Das Portal zeigt einen fertigen Befehl
zum Kopieren. Er fragt den eigenen API-Token **verdeckt** ab (`API-Token:`,
die Eingabe erscheint nicht) und gibt ihn nur über die Standardeingabe an
`curl` bzw. als PowerShell-Variable weiter: Der Token steht weder im
Shell-Verlauf noch in der Prozessliste. Das Portal kennt den Klartext des
Tokens nicht.

macOS / Linux, bash und zsh (Beispiel, die Adresse und die Plattform setzt
das Portal ein; ohne konfigurierte Gateway-URL fehlt der Teil für
`gateway-connect.json`):

```sh
(printf 'API-Token: '; stty -echo; read -r T; stty echo; echo; printf 'Authorization: Bearer %s\n' "$T" | curl -fL -H @- https://GATEWAY/api/connect/v1/download/darwin-arm64 -o gateway-connect && printf 'Authorization: Bearer %s\n' "$T" | curl -fL -H @- https://GATEWAY/api/connect/v1/download/config -o gateway-connect.json && chmod +x gateway-connect) && ./gateway-connect
```

Die runden Klammern halten die Variable `T` in einer Subshell; nach dem
Befehl existiert sie nicht mehr. `&&` startet das Programm nur, wenn alle
Downloads geklappt haben.

Windows (PowerShell):

```powershell
& { $ErrorActionPreference='Stop'; $ProgressPreference='SilentlyContinue'; $s=Read-Host 'API-Token' -AsSecureString; $h=@{Authorization='Bearer '+[Net.NetworkCredential]::new('',$s).Password}; iwr -UseBasicParsing -Headers $h https://GATEWAY/api/connect/v1/download/windows-amd64 -OutFile gateway-connect.exe; iwr -UseBasicParsing -Headers $h https://GATEWAY/api/connect/v1/download/config -OutFile gateway-connect.json; .\gateway-connect.exe }
```

Der Befehl läuft in Windows PowerShell 5.1 und PowerShell 7. Schlägt ein
Download fehl (Token abgelehnt, Adresse falsch, Netzwerk), bricht er mit der
Fehlermeldung ab und startet das Programm nicht, auch keine ältere Kopie im
Ordner. Der Block `& { … }` hält Token, Header und die beiden Einstellungen
(`$ErrorActionPreference`, `$ProgressPreference`) in einem eigenen Bereich;
die PowerShell-Sitzung behält danach keine davon.

Über die Browser-Knöpfe gespeichert heißt das Programm ebenfalls
`gateway-connect` (Windows: `gateway-connect.exe`).

Beide Dateien müssen im **selben Ordner** liegen. Die Adresse in der Datei
ist die konfigurierte öffentliche Adresse des Gateways (ohne den Pfad
`/portal`), sonst die, unter der das Portal aufgerufen wurde; sie enthält
weder Token noch Benutzerangaben.

### macOS: Gatekeeper

Das Programm ist **nicht signiert** (kein Apple-Developer-Konto). Mit `curl`
heruntergeladene Dateien trägt macOS nicht als „aus dem Internet geladen“ ein;
sie starten ohne Rückfrage. Über den Browser heruntergeladene Dateien blockiert
macOS dagegen. Dann:

- nach `chmod +x gateway-connect` und einem ersten Startversuch
  **Systemeinstellungen → Datenschutz & Sicherheit**, nach unten scrollen und
  bei der Meldung zu `gateway-connect` auf **„Dennoch öffnen“** klicken
  (seit macOS 15 gibt es dafür kein Rechtsklick → Öffnen mehr), oder
- im Terminal im Download-Ordner die Datei ausführbar machen (der Browser
  speichert sie ohne Ausführrecht) und die Markierung entfernen:

  ```sh
  chmod +x gateway-connect
  xattr -d com.apple.quarantine gateway-connect
  ```

### Windows: SmartScreen

Beim Start aus dem Browser-Download erscheint „Der Computer wurde durch
Windows geschützt“. **Weitere Informationen → Trotzdem ausführen.** Mit dem
PowerShell-Befehl oben tritt die Meldung in der Regel nicht auf.

## Starten

Ohne Argumente startet das Menü (das funktioniert auch per Doppelklick unter
Windows):

```sh
./gateway-connect
```

1. Anwendung wählen. Die Liste zeigt den aktuellen Zustand
   („eingerichtet, aktiv, …“).
2. Aktion wählen: Gateway einrichten, gespeichertes Gateway aktivieren,
   normalen Account verwenden, Modellkatalog aktualisieren.
3. Beim Einrichten den Token eingeben. **Jedes getippte Zeichen erscheint als
   `*`**, Rücktaste löscht eines, Enter bestätigt, Einfügen funktioniert,
   Strg+C bricht ab. Der Token erscheint nie im Klartext auf dem Bildschirm
   und nie in der Kommandozeile.

Das Programm prüft den Token vor dem Schreiben am Gateway. Meldet das Gateway
„abgelehnt“, erscheint **„Token wurde vom Gateway abgelehnt“** und der Token
wird erneut abgefragt; es wird nichts geändert.

**Vor dem Anwenden das jeweilige Programm vollständig beenden** (Claude
Desktop, Claude Code, Codex, Copilot CLI). Danach neu starten. VS Code darf
laufen; danach neu starten oder das Fenster neu laden.

### Woher die Gateway-Adresse kommt

Reihenfolge:

1. `--url ADRESSE`
2. `gateway-connect.json` (zuerst `--config PFAD`, dann der Ordner des
   Programms, dann das aktuelle Verzeichnis)
3. Eingabe im Terminal, wenn keines von beidem vorhanden ist

Erlaubt sind `https://…` sowie `http://` nur für lokale Adressen
(`localhost`, `127.0.0.1`); Adressen mit Zugangsdaten, Query oder Fragment
werden abgelehnt, ebenso Weiterleitungen.

## Unterbefehle (ohne Menü)

```text
gateway-connect                                 Menü
gateway-connect status
gateway-connect <anwendung> <setup|on|off|update|features> [Optionen]
gateway-connect --version | --help
```

| Anwendung | Befehl |
|---|---|
| Claude Desktop | `claude-desktop` |
| Claude Code (Terminal) | `claude-code` |
| Codex (App und CLI) | `codex` |
| GitHub Copilot CLI | `copilot-cli` |
| VS Code (GitHub Copilot Chat) | `vscode` |
| GitHub Copilot App | `copilot-app` (nur `setup`) |

| Aktion | Bedeutung |
|---|---|
| `setup` | Gateway einrichten bzw. Adresse/Token ändern (fragt den Token ab) |
| `on` | Gespeichertes Gateway wieder aktivieren |
| `off` | Normalen Account verwenden (Gateway ausschalten) |
| `update` | Modellliste vom Gateway neu laden |
| `features` | Nur Codex: Gateway-Funktionen abgleichen (Bildgenerierung), ohne Token; Menüpunkt 5 |
| `status` | Zustand aller Anwendungen anzeigen |

Allgemeine Optionen:

| Option | Wirkung |
|---|---|
| `--url URL` | Gateway-Adresse (überschreibt die Datei) |
| `--config PFAD` | Pfad der `gateway-connect.json` |
| `--timeout SEKUNDEN` | Zeitlimit für Gateway-Abfragen (Standard 30) |
| `--dry-run` | Nur prüfen und anzeigen, **nichts schreiben** |

Empfehlung: jede Aktion zuerst mit `--dry-run` ausprobieren.

Optionen je Anwendung (vollständige Liste: `gateway-connect --help`):

| Anwendung | Optionen |
|---|---|
| `claude-desktop` | `--config-library`, `--desktop-config` (nur `update`), `--manifest`, `--backup-dir`, `--auth-scheme` (nur `setup`) |
| `claude-code` | `--settings`, `--backup-dir`, `--auth-scheme` (nur `setup`), `--from-desktop` (nur `setup`), `--desktop-config`, `--config-library` (beide nur mit `--from-desktop`) |
| `codex` | `--codex-home`, `--codex`, `--provider`, `--model` (nur `setup`), `--output` (nur `update`) |
| `copilot-cli` | `--copilot-home`, `--providers-file`, `--backup-dir`, `--offline wrapper\|warn` (nur `setup`) |
| `vscode` | `--mode byok\|extension` (nur `setup`), `--user-dir`, `--flavor stable\|insiders`, `--backup-dir` |
| `copilot-app` | keine |

`--auth-scheme` ist `bearer` (Standard, richtig für dieses Gateway) oder
`x-api-key` (für andere Gateways). Für die Copilot-Programme gilt die
Einstellung nicht, sie wählen den Header selbst: Die Copilot CLI und die
VS-Code-Erweiterung senden den Token immer als `Authorization: Bearer`,
Copilot Chat im BYOK-Modus für ein Messages-Modell als `x-api-key` und für
jedes andere als `Authorization: Bearer`. Das Gateway nimmt `x-api-key` auf
seinen Anthropic-Routen (`/v1/messages` und verwandte) an, wenn kein
`Authorization`-Header mitkommt.

Fehlt bei `setup` die Wahl `--offline` (Copilot CLI) bzw. `--mode` (VS Code),
fragt das Programm sie vor Adresse und Token im Menü ab; ohne interaktives
Terminal bricht es mit dem Namen der fehlenden Option ab.

## Was wird wohin geschrieben?

Das Programm ändert nur Dateien des eigenen Benutzerkontos, schreibt
atomar, legt vorher private Sicherungen an und erkennt gleichzeitige
Änderungen an den Dateien. Andere Einstellungen (Plugins, Theme,
Berechtigungen, andere Provider, TOML-Kommentare) bleiben erhalten.

### Claude Desktop

| Datei | Inhalt |
|---|---|
| `…/Claude-3p/configLibrary/<id>.json` | Gateway-Profil mit Adresse, Token und Modellliste |
| `…/Claude-3p/configLibrary/_meta.json` | aktives Profil |
| `…/claude_desktop_config.json` | Betriebsart (Gateway oder normaler Account) |
| `~/.claude/desktop-gateway-models.json` | Alias-Liste **ohne** Token |

Die Profilbibliothek liegt unter macOS in
`~/Library/Application Support/Claude-3p/configLibrary`, unter Windows in
`%LOCALAPPDATA%\Claude-3p\configLibrary` (ältere Installationen:
`%APPDATA%`). `CLAUDE_USER_DATA_DIR` oder `--config-library` überschreiben das.

### Claude Code im Terminal

| Datei | Inhalt |
|---|---|
| `~/.claude/settings.json` (bzw. `$CLAUDE_CONFIG_DIR/settings.json`, `--settings`) | `env.ANTHROPIC_BASE_URL`, `env.ANTHROPIC_AUTH_TOKEN` (bzw. `ANTHROPIC_API_KEY`), Standard- und Familienmodelle, `modelPicker` |
| `gateway-switch-state.json` neben der `settings.json` | gespeicherte Werte beider Betriebsarten |

Danach Claude Code neu starten und `/model` öffnen. Eigene Modelle erhalten
Beschreibungen (Kontextgröße, Vision, Tools, „Reasoning“ bei Modellen mit
Reasoning-Stufen); für Original-Anthropic-Modelle
liegen die Texte aus Claude Code 2.1.292 bei. Die Einstellungen können durch
im Terminal gesetzte Variablen (z. B. `ANTHROPIC_MODEL`), Projekt-Einstellungen
oder organisatorische Richtlinien übersteuert werden; das Programm warnt
davor. Es ändert keine Shell-Startdateien und führt keine An- oder Abmeldung
durch.

Mit `--from-desktop` übernimmt `claude-code setup` Adresse, Token und
Modellnamen aus dem aktiven Claude-Desktop-Profil.

### Codex (App und CLI)

| Datei | Inhalt |
|---|---|
| `$CODEX_HOME/config.toml` (Standard `~/.codex/config.toml`) | Provider, Standardmodell, Token |
| `$CODEX_HOME/model_catalog-local.json` | geprüfter Modellkatalog |
| `$CODEX_HOME/gateway-switch-state.json` | gespeicherte Werte beider Betriebsarten |

App und CLI lesen dieselbe Konfiguration. Die Änderung wird vor dem
Aktivieren mit Codex selbst in einem temporären Verzeichnis geprüft.

**Bildgenerierung und Websuche.** Codex bietet sein eingebautes
Bildwerkzeug nur an, wenn beim Provider ein nicht leerer Header
`x-openai-actor-authorization` in `http_headers` steht. Seine eigenständige
Websuche (`web.run`) bietet es GPT-Modellen an, wenn dieser Header gesetzt ist
oder der Provider `supports_standalone_web_search = true` enthält; ohne beides
gibt es für GPT-Modelle in Codex keine Websuche. `gateway-connect codex setup`
fragt dafür beim Gateway `GET /v1/codex/features` ab und setzt beides getrennt:
den Header, wenn das Gateway dem Token Bildgenerierung (`gpt-image-2`)
bereitstellt, und `supports_standalone_web_search`, wenn es Websuche
bereitstellt; andernfalls entfernt es den Header bzw. den Schlüssel wieder. Ein
Token mit Websuche, aber ohne Bildgenerierung bekommt also nur das Flag. Lokale
Modelle erhalten die Websuche des Gateways über das Responses-Werkzeug
`web_search` unabhängig davon. Der Header-Wert ist die feste Kennung
`op-ai-gateway`: eine Markierung, kein Geheimnis und niemals der Token; das
Gateway wertet sie nicht aus und leitet sie nicht weiter. Ein älteres Gateway
ohne diesen Endpunkt (404) bekommt weder Header noch Flag, `setup` gelingt
trotzdem. Lässt sich der Endpunkt aus anderem Grund nicht abfragen (Fehler,
Zeitüberschreitung), bleiben beide weg und `setup` weist darauf hin. Ändert
sich die Codex-Einstellung des Tokens später (oder stammt die Konfiguration von
einer älteren Version), gleicht `gateway-connect codex features` (Menüpunkt 5,
mit `--dry-run` nur als Vorschau) Header und Flag ab: Es fragt
`/v1/codex/features` mit dem gespeicherten Provider ab, braucht also den Token
nicht erneut, setzt oder entfernt beides, lässt andere `http_headers`
unberührt und schreibt `config.toml` nur bei einer Änderung (mit Sicherung).
Ist der Endpunkt nicht abfragbar, bricht die Aktion mit einem Fehler ab und
ändert nichts; ein älteres Gateway (404) entfernt Header und Flag.
`update` (Modellliste) und `--output` berühren weder den Header noch `supports_standalone_web_search`. `gpt-image-2` selbst kommt nicht in den
Modellkatalog, es ist kein Chat-Modell.

**Reasoning-Stufen.** Welche Reasoning-Stufen Codex für ein Modell anbietet,
bestimmt das Gateway: Meldet `/v1/models` für ein Modell ein
`reasoning`-Objekt, übernimmt der Katalog dessen Stufen (aufsteigend
geordnet) und dessen Standardstufe; die Stufe „aus“ (`off`) heißt in Codex
`none`. Die Beschreibungen sind allgemein gehalten:

| Stufe in Codex | Beschreibung |
|---|---|
| `none` | Kein Reasoning; direkte Antwort |
| `minimal` | Minimaler Reasoning-Aufwand |
| `low` | Weniger Reasoning-Aufwand |
| `medium` | Mittlerer Reasoning-Aufwand |
| `high` | Hoher Reasoning-Aufwand |
| `xhigh` | Sehr hoher Reasoning-Aufwand |
| `max` | Maximaler Reasoning-Aufwand |

Unbekannte Stufennamen werden übergangen. Die Standardstufe ist die Stufe,
die das Gateway sendet, wenn ein Client keine angibt; sie ist optional.
Nennt das Gateway keine (oder eine, die es nicht anbietet), schreibt der
Katalog `default_reasoning_level: null` und behält die Stufen: Codex sendet
dann keine Stufe, solange keine gewählt ist, und das Modell nutzt seinen
eigenen Standard. Ohne `reasoning`-Objekt behält ein Modell die Stufen aus
dem eingebauten bzw. dem bisherigen Katalog. Die Stufen und die
Standardstufe pflegt die Administration im Gateway am Modell-Mapping; nach
einer Änderung `gateway-connect codex update` ausführen.

**Hinweis zum Update.** Frühere Versionen setzten für Qwen 3.8 per
Namensregel die Standardstufe `xhigh`, später leitete gateway-connect eine
fehlende Standardstufe aus den Stufen ab. Beides entfällt: Ohne Standardstufe
im Gateway hat ein Modell nach `gateway-connect codex update` keine. Wer für
Qwen 3.8 weiter `xhigh` als Standard möchte, setzt am Mapping im Gateway
„Stufen festlegen“ mit der Standard-Stufe „Sehr hoch“.

### GitHub Copilot CLI

| Datei | Inhalt |
|---|---|
| `providers.json` im Copilot-Verzeichnis (`$COPILOT_HOME`, sonst `~/.copilot`; `$COPILOT_PROVIDERS_CONFIG` bzw. `--providers-file` überschreiben den Pfad) | je Protokoll ein Provider (`op-ai-gateway-messages`, `op-ai-gateway-responses`, `op-ai-gateway-chat`) mit Adresse und Token, dazu je Chat-Modell ein Eintrag |
| `<Copilot-Verzeichnis>/bin/copilot` (Windows: `copilot.cmd`) | nur im Modus `wrapper`: kleiner Starter, der `COPILOT_OFFLINE=true` setzt und die echte Copilot CLI startet; enthält keinen Token |
| `gateway-switch-state.json` im Copilot-Verzeichnis | gewählter Offline-Modus, Pfad der echten CLI, nach `off` die Gateway-Einträge (mit Token) |

Das Gateway sagt je Modell, über welches Protokoll es ohne Übersetzung
läuft (Anthropic Messages, OpenAI Responses oder Chat Completions); jedes
Modell wird über dieses Protokoll angebunden. Kennt das Gateway keines, läuft
das Modell über Chat Completions (das Gateway übersetzt dann). Eigene
Provider und Modelle in der `providers.json` bleiben erhalten. In der CLI
heißen die Modelle `<Provider>/<Modell-ID>`, z. B.
`--model op-ai-gateway-messages/claude-sonnet`; `/model` listet sie.

**Nur über das Gateway.** Die Copilot CLI hat keine dauerhafte Einstellung,
die sie von GitHub fernhält; das leistet nur die Umgebungsvariable
`COPILOT_OFFLINE=true`. `setup` fragt deshalb (oder `--offline`):

- `wrapper`: `gateway-connect` legt den Starter `<Copilot-Verzeichnis>/bin/copilot`
  an. Er wirkt nur, wenn dieses Verzeichnis im `PATH` **vor** der echten
  Copilot CLI liegt. Ist das noch nicht so, gibt `setup` die Zeile aus, die
  man einmal in die Shell-Startdatei (z. B. `~/.zshrc`) einträgt bzw. unter
  Windows einmal in PowerShell ausführt.
- `warn`: Es wird kein Starter angelegt; `setup` gibt die Zeile
  `export COPILOT_OFFLINE=true` (Windows: `setx COPILOT_OFFLINE true`) aus,
  die man selbst setzt.

`gateway-connect` ändert keine Shell-Startdateien. Solange das Gateway aktiv
ist, warnt `status`, wenn der Starter fehlt oder im `PATH` hinter der echten
CLI liegt, wenn die echte CLI verschwunden ist, wenn im Modus `warn`
`COPILOT_OFFLINE=true` fehlt und wenn `GH_TOKEN`, `GITHUB_TOKEN` oder
`COPILOT_GITHUB_TOKEN` gesetzt sind (damit meldet sich die CLI ohne
Offline-Modus bei GitHub an). Wer die echte CLI über ihren vollen Pfad
startet, umgeht den Starter.

Der Windows-Starter (`copilot.cmd`) ruft die per npm installierte CLI mit
`call` auf. Dabei ersetzt Windows `%VARIABLE%` in den Argumenten ein zweites
Mal und verdoppelt `^` in Argumenten mit Anführungszeichen; solche Argumente
kommen verändert bei der CLI an. Unter Windows steht außerdem der
System-`PATH` vor dem des Benutzers: Eine systemweit installierte Copilot CLI
bleibt dann vor dem Starter (`status` warnt).

`update` lädt die Modellliste mit der gespeicherten Adresse und dem
gespeicherten Token neu.

### VS Code (GitHub Copilot Chat)

VS Code wird in einer von zwei Betriebsarten angebunden; `setup` fragt (oder
`--mode`). Ein erneutes `setup` mit der anderen Betriebsart wechselt; es ist
immer nur eine aktiv, damit kein Modell doppelt erscheint.

In beiden Betriebsarten schaltet `gateway-connect` die eigene
Code-Vervollständigung von GitHub Copilot ab (`github.copilot.enable` auf
`{"*": false}`, `github.copilot.nextEditSuggestions.enabled` auf `false`),
weil sie am Gateway vorbeiläuft. `off` stellt die früheren Werte wieder her;
ein danach selbst geänderter Wert bleibt unberührt. `status` warnt, solange
eine der beiden Einstellungen wieder an ist; `update` bzw. `on` schaltet sie
auch bei einer älteren Einrichtung ab. Solange das Gateway an ist, setzt
`update` sie auch dann wieder ab, wenn sie selbst wieder eingeschaltet wurden;
der gemerkte frühere Wert bleibt dabei erhalten und kommt mit `off` zurück.
**Ghost Text** (Code-Vervollständigung
über das Gateway) gibt es nur im Extension-Modus: Dort den Befehl **„OP AI
Gateway: Select completion model“** ausführen und ein Modell wählen.

- **BYOK** (`--mode byok`, nur Chat): Copilot Chat spricht das Gateway selbst über
  einen „Custom Endpoint“ an. `gateway-connect` trägt die Gruppe
  **OP AI Gateway** mit allen Chat-Modellen in die `chatLanguageModels.json`
  ein, jedes Modell mit dem Protokoll, über das das Gateway es ohne
  Übersetzung bedient. VS Code nimmt den Schlüssel einer solchen Gruppe nur
  aus seinem eigenen Geheimspeicher an; `gateway-connect` schreibt ihn daher
  **nicht**. Den Token einmal in VS Code eintragen: Befehl
  **„Chat: Manage Language Models“** (deutsche Oberfläche: „Chat:
  Sprachmodelle verwalten“) öffnen, ein beliebiges Modell der Gruppe
  OP AI Gateway mit der rechten Maustaste anklicken und **„Update API Key“**
  wählen; der Schlüssel gilt für die ganze Gruppe. (Die Kopfzeile der Gruppe
  mit dem Zahnrad zeigt VS Code nur, solange es mehr als eine Gruppe gibt,
  nach dem Abmelden von GitHub Copilot also meist nicht.)
  `status` warnt, solange er fehlt. `update` fragt den Token jedes Mal ab, um
  die Modellliste zu lesen, und speichert ihn nirgends.
- **Extension** (`--mode extension`): `gateway-connect` lädt die
  Erweiterung **OP AI Gateway** mit dem Token vom Gateway, prüft sie gegen
  die SHA-256-Prüfsumme des Gateways und installiert sie mit
  `code --install-extension`. Den Token übergibt es in einer einmaligen,
  privaten Übergabedatei, die die Erweiterung beim nächsten Start in den
  Geheimspeicher von VS Code übernimmt und löscht (`status` zeigt
  „Token liegt bereit …“, solange das nicht geschehen ist). Danach hält die
  Erweiterung ihre Modellliste und sich selbst aktuell: Sie installiert jeden
  Build des Gateways, dessen Prüfsumme von der installierten abweicht, auch
  bei gleicher Version (Abschalten über die Einstellung
  `opAiGateway.autoUpdate`). `update` muss die Erweiterung in diesem Modus
  nicht aktualisieren; es schaltet nur GitHub Copilots eigene
  Code-Vervollständigung wieder ab, falls sie wieder eingeschaltet wurde.
  Bietet das Gateway keine Erweiterung an (die Agents wurden nicht
  mit `BUILD_AGENTS` gebaut), bricht `setup` ab; dann `--mode byok`
  verwenden. Mehr zur Erweiterung: [`vscode-extension/README.md`](../vscode-extension/README.md).

**Denkaufwand.** Modelle, für die das Gateway Reasoning-Stufen veröffentlicht,
bekommen in beiden Betriebsarten im Modell-Auswahlmenü von Copilot Chat eine
Einstellung **„Effort Level“**; die gewählte Stufe geht mit jeder Anfrage an
das Gateway. Im BYOK-Modus schreibt `gateway-connect` dazu
`supportsReasoningEffort` (die Stufen) und `reasoningEffortFormat` (das
Protokoll des Modells) in den Modelleintrag. VS Code schickt dort **immer**
eine Stufe mit, auch ohne Auswahl: `medium` oder `high`, wenn das Modell sie
anbietet, sonst die erste Stufe der Liste. Fehlt eine der beiden, setzt
`gateway-connect` die Standardstufe des Gateways an den Anfang und, wenn es
keine gibt, `off` ans Ende, damit Reasoning nicht ungewollt abgeschaltet
wird. Im Extension-Modus ist die Standardstufe des Gateways vorausgewählt;
ohne eine schickt die Erweiterung erst nach einer Auswahl eine Stufe.

| Datei | Inhalt |
|---|---|
| `chatLanguageModels.json` im VS-Code-Benutzerverzeichnis | nur BYOK: Gruppe „OP AI Gateway“ mit Modellen und Adressen, **ohne** Token |
| `settings.json` im VS-Code-Benutzerverzeichnis | `chat.agentHost.byokModels.enabled`, `chat.byokUtilityModelDefault`, `chat.utilityModel`, `chat.utilitySmallModel` (Hilfsanfragen gehen an ein Gateway-Modell), `github.copilot.enable` (`{"*": false}`) und `github.copilot.nextEditSuggestions.enabled` (`false`) (Copilots eigene Code-Vervollständigung aus) |
| `globalStorage/op-ai-gateway.op-ai-gateway/handoff.json` im Benutzerverzeichnis | nur Extension: Übergabedatei mit Adresse, Token und Prüfsumme der installierten Erweiterung (0600), wird nie gesichert und von der Erweiterung gelöscht |
| `op-ai-gateway/gateway-switch-state.json` im Benutzerverzeichnis | Betriebsart, die vorherigen Werte der sechs Einstellungen, eine gespeicherte Gruppe; **kein** Token |

Das Benutzerverzeichnis ist unter macOS
`~/Library/Application Support/Code/User`, unter Linux `~/.config/Code/User`,
unter Windows `%APPDATA%\Code\User` (Insiders: `Code - Insiders`, mit
`--flavor insiders`); `--user-dir` gibt es direkt an. Beide JSON-Dateien
dürfen Kommentare enthalten; sie und alle anderen Einträge bleiben erhalten.
`gateway-connect` richtet nur das Standardprofil von VS Code ein; benannte
Profile (`User/profiles/<id>/…`) haben eigene Dateien und werden in dieser
Version nicht berücksichtigt.

**Einmalig in VS Code von GitHub Copilot abmelden.** VS Code hat keine
Einstellung, die nur die Copilot-eigenen Modelle ausblendet; angemeldet
bleiben sie nutzbar und laufen am Gateway vorbei. Nach `setup` bzw. `on`
deshalb einmal über das Konten-Menü (Personensymbol unten links) von GitHub
Copilot abmelden. Copilot Chat funktioniert mit den Gateway-Modellen ohne
GitHub-Anmeldung. Im Extension-Modus zeigt die Erweiterung eine Warnung in
der Statusleiste, solange Copilot-Modelle nutzbar sind; im BYOK-Modus gibt
es diese Prüfung nicht.

### GitHub Copilot App

Wo die Copilot App ihre Provider-Einstellungen ablegt, ist nicht
dokumentiert; `gateway-connect` schreibt dort deshalb nichts.
`gateway-connect copilot-app setup` prüft den Token am Gateway und gibt je
Protokoll aus, was in der App unter **Einstellungen → Model providers**
einzutragen ist: Provider-Typ, Basis-URL und Modell-IDs. Den Gateway-Token
dort als API-Schlüssel eintragen (er wird nicht angezeigt; die App legt ihn
im Schlüsselspeicher des Systems ab). `status` kann die App nicht prüfen und
meldet „nicht eingerichtet“ mit dem Hinweis auf die Einrichtung von Hand.
`on`, `off` und `update` gibt es für die App nicht; nach Änderungen am
Gateway `setup` erneut ausführen und die Werte abgleichen.

Die Copilot App verlangt eine GitHub-Anmeldung, und GitHubs eigene Modelle
bleiben dort auswählbar: Dass sie nur über das Gateway läuft, lässt sich in
der App **nicht erzwingen**.

## Sicherungen und Wiederherstellung

Vor jeder Änderung entsteht eine **private Sicherung** (Rechte nur für den
Benutzer; unter Windows per ACL). Unveränderte Ergebnisse erzeugen keine neue
Sicherung.

| Anwendung | Sicherungsordner (Standard) | Namensschema |
|---|---|---|
| Claude Desktop | `~/.claude/backups` (`--backup-dir`) | `desktop-gateway-setup-…`, `desktop-gateway-switch-…` |
| Claude Code | `backups` neben der `settings.json` (`--backup-dir`) | `cli-gateway-setup-…`, `cli-gateway-switch-…` |
| Codex | `backups` im Codex-Verzeichnis (`setup`, `on`, `off`, `features`); bei `update` `backups` neben dem Katalog | `gateway-setup-…` (auch `features`); `update`: `model-catalog-sync-…` |
| Copilot CLI | `backups` neben der `providers.json` (`--backup-dir`) | `copilot-cli-setup-…`, `copilot-cli-switch-…`, `copilot-cli-update-…` |
| VS Code | `op-ai-gateway/backups` im VS-Code-Benutzerverzeichnis (`--backup-dir`) | `vscode-setup-…`, `vscode-switch-…`, `vscode-update-…` |

In jedem Sicherungsordner nennt eine Beschreibungsdatei die Originaldateien:
`state.json` bei Claude Desktop, Claude Code, Copilot CLI und VS Code,
`restore-info.json` bei Codex. Die Übergabedatei des VS-Code-Extension-Modus
wird bewusst nicht gesichert (sie enthält den Token). Zum
Wiederherstellen das Programm beenden und die gesicherten Dateien an ihren
ursprünglichen Ort zurückkopieren. Schlägt eine Änderung mitten im Schreiben
fehl, macht das Programm sie selbst rückgängig.

## Gateway ein- und ausschalten

`off` schaltet auf den normalen Account zurück, `on` aktiviert das
gespeicherte Gateway wieder. Beides **fragt das Gateway nicht** und braucht
keinen Token; einzige Ausnahme ist `vscode on` im Extension-Modus (siehe
unten). Claude Desktop und Claude Code schalten unabhängig voneinander.

- **Claude Desktop**: wählt das normale Claude-Konto bzw. wieder das
  Gateway-Profil aus.
- **Codex**: stellt die vorherige OpenAI-Konfiguration her bzw. die des
  Gateways.
- **Claude Code**: `off` entfernt Gateway-Adresse, Token und Modelleinträge
  aus der `settings.json` und stellt die früheren Werte des normalen Accounts
  her (nicht vorhandene Schlüssel werden entfernt); `on` kehrt das um.
  Alles andere in der `settings.json` bleibt unberührt.
- **Copilot CLI**: `off` nimmt die Gateway-Provider und -Modelle aus der
  `providers.json` (sie bleiben samt Token in der
  `gateway-switch-state.json`) und entfernt den Starter; die CLI nutzt dann
  wieder GitHub Copilot. `on` stellt beides wieder her. Eine
  Mischung aus Gateway-Modellen und GitHub gibt es nicht. Wer
  `COPILOT_OFFLINE=true` selbst gesetzt hat, muss es für GitHub Copilot
  wieder entfernen (`off` weist darauf hin).
- **VS Code**: `off` setzt die sechs Einstellungen auf ihre früheren Werte
  zurück, soweit sie noch den von `gateway-connect` gesetzten Wert haben, und
  nimmt im BYOK-Modus die Gruppe aus der `chatLanguageModels.json` (der
  Verweis auf VS Codes gespeicherten Schlüssel bleibt in der
  `gateway-switch-state.json`, nach `on` gilt er wieder). Im Extension-Modus
  **deinstalliert** `off` die Erweiterung (der Befehl `code` kann sie nicht
  nur deaktivieren); `on` lädt und installiert sie deshalb neu vom Gateway
  und fragt dafür den Token ab. Für GitHub Copilot danach in VS Code wieder
  bei GitHub anmelden.
- **Copilot App**: kein `on`/`off`; die Provider in der App selbst entfernen
  oder hinzufügen.

Ist ein Gateway gerade ausgeschaltet, stellt `setup` zuerst den aktuellen
Zustand wieder her und übernimmt ihn als neuen „Normalzustand“ des
Accounts; `update` erneuert bei ausgeschaltetem Gateway nur die gespeicherten
Werte, ohne umzuschalten.

## Sicherheit: Dateien mit Token nicht weitergeben

Der Token steht lokal in der jeweiligen Konfiguration. **Diese Dateien und
ihre Sicherungen nicht weitergeben**, nicht in Tickets oder Chats einfügen und
nicht in Repositories einchecken:

- Claude Desktop: das Profil in der `configLibrary` und seine Sicherungen.
- Claude Code: `settings.json` **und `gateway-switch-state.json`**. Nach
  `off` steht der Gateway-Token **nur noch in der `gateway-switch-state.json`**
  (die Datei hält die Werte, damit `on` ihn wiederherstellen kann). Sie hat
  dieselben privaten Rechte wie die `settings.json` und gilt für die
  Weitergabe genauso als vertraulich.
- Codex: `config.toml` (der Token steht dort lokal) und ihre Sicherungen.
- Copilot CLI: `providers.json` (Token im Klartext, Rechte nur für den
  Benutzer), ihre Sicherungen und die `gateway-switch-state.json` im
  Copilot-Verzeichnis (nach `off` steht der Token nur noch dort).
- VS Code: Im BYOK-Modus liegt der Token nur im Geheimspeicher von VS Code;
  `gateway-connect` schreibt ihn in keine Datei. Im Extension-Modus liegt er
  bis zum nächsten Start von VS Code in der Übergabedatei `handoff.json`
  (Rechte nur für den Benutzer, ohne Sicherung), danach nur im
  Geheimspeicher. Die Befehle „OP AI Gateway: Sign in“ und „Sign out“ der
  Erweiterung setzen bzw. entfernen ihn dort.
- Copilot App: Der Token liegt im Schlüsselspeicher des Systems, den die App
  verwaltet; `gateway-connect` gibt ihn nicht aus.
- Die heruntergeladene `gateway-connect.json` enthält **keinen** Token und
  darf weitergegeben werden.

Ein Token, der versehentlich offengelegt wurde, im Portal widerrufen und neu
ausstellen.

## Codex-Programmdatei und Version

Das Programm sucht die Codex-Programmdatei in dieser Reihenfolge:

- **macOS:** die in der App mitgelieferte Programmdatei (`/Applications`, dann
  `~/Applications`), danach `PATH`. Die App kommt zuerst, damit eine
  vergessene ältere Homebrew-CLI die neuere der App nicht verdeckt. Eine
  bewusst installierte neuere eigenständige CLI verliert dadurch gegen die
  App; sie lässt sich mit `--codex PFAD` oder `CODEX_CLI_PATH` erzwingen.
- **Windows:** von der App angelegte Ordner unter `%LOCALAPPDATA%\OpenAI\Codex\bin`
  (einschließlich Versions-Unterordnern, `.staging-*` wird übergangen), übliche
  Installationsorte, registrierte Store-Pakete (Abfrage per PowerShell,
  Zeitlimit 10 Sekunden), zuletzt `PATH`. Die App nach der Installation einmal
  starten und vor dem Setup beenden.
- Wrapper wie `.cmd`/`.bat` werden abgelehnt; gebraucht wird die native
  Programmdatei.

Die gefundene Version muss `debug models --bundled`, `debug models`,
`app-server --stdio` sowie die Aufrufe `config/read` und `config/batchWrite`
unterstützen und den Gateway-Katalog annehmen. Eine Mindestversion nennt das
Programm nicht (Codex dokumentiert keine), es blockiert auch nicht wegen der
Versionsnummer. `status` zeigt die gefundene Version (`Codex-CLI 0.137.0`).

**Zu alte Codex-CLI.** Eine ältere CLI lehnt den Gateway-Katalog ab; beobachtet
wurde das bei einer Homebrew-Codex 0.137, die ihn beim Laden mit einem
„missing field …“-Fehler zurückweist. Schlägt die
Katalogprüfung, `debug models` oder der Aufruf `config/batchWrite` fehl
(nicht bei einem Zeitlimit und nicht, wenn Codex die Änderung wegen
verwalteter Vorgaben ablehnt), ergänzt das Programm die Fehlermeldung um die
benutzte Programmdatei und ihre Version,
etwa: `Gefundene Codex-CLI: /opt/homebrew/bin/codex (Version 0.137.0). Ältere
Versionen lehnen den Gateway-Katalog ab; die aktuelle Codex-App installieren
oder mit --codex eine neuere CLI angeben.` Es ändert dabei nichts. Abhilfe:
die Codex-App aktualisieren bzw. installieren (unter macOS wird ihre CLI
bevorzugt) oder mit `--codex PFAD` bzw. `CODEX_CLI_PATH` eine neuere CLI
angeben.

## Hinweise

- Das Programm schreibt keine Anmeldedaten des Claude-, OpenAI- oder
  GitHub-Accounts (kein `auth.json`, kein Schlüsselbund), meldet bei GitHub
  weder an noch ab und legt keinen Hintergrunddienst an.
- Die Konfigurationsformate der Clients ändern sich mit deren Versionen. Falls
  nach einem App-Update etwas nicht mehr funktioniert, `gateway-connect update`
  bzw. `setup` erneut ausführen; bei Problemen die Version von
  `gateway-connect --version` und des Clients angeben.
- Ein nativer Test unter Windows fand bisher nicht statt; die Windows-Pfade
  sind per Test mit nachgebildeter Umgebung abgedeckt. Das gilt auch für den
  Copilot-CLI-Starter `copilot.cmd` und den Aufruf von `code.cmd`.
- Für die Copilot-Programme empfiehlt sich je Programm ein eigener API-Token:
  Das Gateway ordnet die Nutzung dem Token zu.
