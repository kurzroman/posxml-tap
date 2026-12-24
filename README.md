# posxml-tap

Hängt sich zwischen Kasse und Hotelsystem (POSXML), leitet den Verkehr weiter und
zeichnet beide Richtungen auf. Optional ergänzt es `SingleAmount` in `CloseInvoice`.

Zwei gleichwertige Fassungen mit denselben Optionen:

- `posxml_tap.py`: Python ab 3.9, ohne weitere Pakete
- `windows/`: Go-Quellcode für `posxml-tap.exe` (Windows 10 oder neuer, 64 Bit)

## Starten

    posxml-tap.exe --route 0.0.0.0:9100=127.0.0.1:8097 --single-amount
    python posxml_tap.py --route 0.0.0.0:9100=127.0.0.1:8097 --single-amount

Unter Windows alternativ `windows/start.bat` anpassen und neben die EXE legen.
Die Kasse muss danach den Port des Taps (hier 9100) ansprechen.

| Option | Bedeutung |
| --- | --- |
| `--route [BIND:]PORT=HOST:PORT` | Lauschadresse und Ziel, mehrfach möglich. Ohne BIND nur lokal erreichbar. |
| `--single-amount` | Fügt `SingleAmount` = `TotalAmount` / `Quantity` live in `POST .../CloseInvoice` ein. |
| `--log-dir ORDNER` | Ordner der Aufzeichnungen, Standard `recordings` |
| `--keep-days TAGE` | Löscht ältere Aufzeichnungen, Standard 30, `0` = nie |
| `--idle SEK` | Stille, nach der eine Nachricht als fertig gilt, Standard 0.5 |
| `--unmasked` | Kartendaten nicht maskieren, Rohbytes mitschreiben. Nur mit Testkarten! |

Ohne `--single-amount` werden alle Bytes unverändert weitergeleitet. Mit der Option
bleibt alles unverändert, was nicht eindeutig verstanden wird (kein HTTP, chunked,
Menge 0, vorhandenes `SingleAmount`). TLS wird nicht entschlüsselt.

## Aufzeichnung

Eine Datei pro Tag, eine JSON-Zeile pro Nachricht. `direction` ist `client->target`,
`target->client` oder `broker->target` (geänderte Fassung, folgt auf ihr Original).

Tagesdateien, deren Datum mehr als 30 Tage zurückliegt, werden beim Start und danach
stündlich gelöscht (`--keep-days`). Andere Dateien im Ordner bleiben unberührt.

Kartennummern, Track-Daten, CVV und PIN werden anhand bekannter Muster und Feldnamen
maskiert. Namen, Zimmer und Beträge stehen im Klartext: Zugriff auf den Ordner beschränken.

## Bauen und testen

GitHub Actions testet beide Fassungen bei jedem Push unter Windows und stellt die EXE
samt `start.bat` im jeweiligen Lauf als Artefakt `posxml-tap-windows` bereit.
Ein gepushter Tag wie `v0.1.0` erzeugt daraus zusätzlich ein GitHub-Release.

    cd windows
    GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -o posxml-tap.exe .

    python3 -m unittest                          # Python-Fassung
    BROKER=/pfad/zum/programm python3 -m unittest  # kompilierte Fassung (macOS/Linux)
