# OASA – kísérleti Go-változat

English: [experimental-go.md](experimental-go.md)

**Nem éles üzemre kész.** A rögzítő, a helyreállítás és a telepítési
határfelületek kísérletiek; rövid helyi tesztek nem igazolják a folyamatos
üzemet. A régi Python-kiszolgáló nem biztonságos nyilvános használatra.
Ne futtassa a két változatot ugyanazon az adattáron egyszerre.

## Telepítés

Az `install.sh` Linuxon systemd szolgáltatásként telepíti az OASA-t. A
forráskönyvtárból kell futtatni; a `./install.sh --help` sorolja fel a
kapcsolókat.

```sh
./install.sh --dry-run          # minden lépés kiírása, semmi nem változik, root nem kell
sudo ./install.sh               # telepítés vagy frissítés
sudo ./install.sh --uninstall   # szolgáltatás és program eltávolítása, az adatok maradnak
```

Mit csinál:

1. Ellenőrzi az FFmpeg-et és az ffprobe-ot a `libopus` és `libmp3lame`
   kódolóval, a Go 1.24+ verziót és a C fordítót. A hiányzó csomagokat csak
   `--install-deps` mellett telepíti (apt, dnf vagy pacman); egyébként
   megáll és megírja, mi hiányzik. A `--binary FÁJL` fordítás helyett kész
   programot telepít.
2. CGO-val lefordítja az `oasa` programot (`sudo` esetén a hívó
   felhasználóként).
3. Létrehozza az `oasa` rendszerfelhasználót (bejelentkezés nélkül), a
   `/var/lib/oasa` (0750, `oasa` tulajdonában) és az `/etc/oasa` (0750,
   `root:oasa`) könyvtárat.
4. A programot atomi cserével a `/usr/local/bin/oasa` helyre telepíti.
5. Az `/etc/oasa/oasa.env` fájlt (0640, `root:oasa`) **csak akkor hozza
   létre, ha még nincs**, az adattárral, a figyelési címmel, az FFmpeg
   útvonalakkal, a nyelvvel (`--language KÓD`) és
   `OASA_SECURE_COOKIES=false` értékkel. Új, üres adattárhoz 16 karakteres
   adminisztrátor-azonosítót és 24 karakteres jelszót generál, beírja a
   fájlba és egyszer megmutatja. Meglévő adatbázisnál (például
   átköltöztetettnél) nem generál adminisztrátort.
6. A [deploy/oasa.service](../deploy/oasa.service) alapján a választott
   útvonalakkal és felhasználóval megírja az
   `/etc/systemd/system/oasa.service` egységet (megerősítve:
   `NoNewPrivileges`, `ProtectSystem=strict`, `ProtectHome`, írás csak az
   adattárba, jogosultságok (capabilities) nélkül, rendszerhívás-szűrővel és a
   kernel beállításaihoz hozzáférés nélkül), a napi mentés időzítőjével együtt
   engedélyezi és elindítja (`--no-start` esetén nem), és
   megvárja, hogy válaszoljon a figyelési címen.

Újrafuttatva frissít: a programot és az egységet lecseréli és újraindítja a
szolgáltatást; az adattár és a beállítások változatlanok maradnak. A meg nem
ismételt kapcsolók a telepített értéket tartják meg: a `--prefix`, a
`--config-dir` és a `--user` értéke a telepített egységből, az adattár és a
figyelési cím az `oasa.env` `OASA_STORAGE` és `OASA_LISTEN` sorából jön. Az
egység így az `oasa.env` fájlban megváltoztatott adattárat is követi. Az
`oasa.env` fájlban lévőtől eltérő `--data-dir` értéket a telepítő
visszautasítja. Az `--uninstall` után az egység már nincs meg, ezért a
`--prefix`, a `--config-dir` és a `--user` kapcsolót adja meg újra. Az
eltávolítás a felvételeket, az adatbázist és a beállításokat sosem törli,
csak kiírja az útvonalukat. Kapcsolók: `--prefix`, `--data-dir`,
`--config-dir`, `--user`, `--listen` (csak loopback), `--language`, `--env-file FÁJL`, `--binary`,
`--install-deps`, `--no-start`, `--dry-run`, `--root KÖNYVTÁR` (telepítés egy
könyvtárba felhasználó, tulajdonos és systemd változtatása nélkül, csomagoláshoz
és tesztekhez) és `-y`.

Az egység `ProtectHome` beállítása elrejti a szolgáltatás elől a `/home`, a
`/root` és a `/run/user` könyvtárat, ezért a telepítő az ott lévő
`--data-dir` és `--prefix` értéket visszautasítja. Ha a nagy lemez a `/home`
alatt van, csatolja egy könyvtárát bind mounttal máshová, például a
`/home/radio/oasa` könyvtárat a `/srv/oasa` alá, és telepítsen a
`--data-dir /srv/oasa` kapcsolóval. Egy saját, más `ProtectHome` értéket adó
kiegészítő fájl (`systemctl edit oasa`) feloldja a tiltást, és a frissítések
után is megmarad.

### Frissítés, visszaállás és helyi mentések

Mielőtt a frissítés újraindítaná a szolgáltatást, a telepítő az adatbázist a
tárhely `local-backups` mappájába másolja, a lecserélt programot pedig
`/usr/local/bin/oasa.previous` néven megtartja. Ha az új verzió nem működik:

```sh
sudo install -m 0755 /usr/local/bin/oasa.previous /usr/local/bin/oasa
sudo systemctl restart oasa.service
```

Ha a régebbi program ezután nem fogadja el az adatbázist, vagy hibásak az
adatok, állítsa vissza a frissítés előtt készült másolatot is (lentebb).

Az `oasa-backup.timer` naponta lemásolja az adatbázist az
`oasa backup MAPPA [--keep N]` paranccsal; a legújabb 14 marad meg. A parancs
az OASA futása közben is működik, ellenőrzi a másolatot, és úgy írja ki, hogy
csak a szolgáltatás felhasználója olvashatja, mert jelszó-hasheket és mentett
kulcsokat tartalmaz. Ezek a másolatok az adatokkal azonos lemezen vannak,
ezért a lemez elvesztése ellen nem védenek: másolja át őket egy másik gépre,
vagy állítsa be a titkosított S3/FTP mentést
([Adatbázis-mentés](#adatbázis-mentés)). A felvételek nem részei a
mentésnek. Azonnali mentés: `sudo systemctl start oasa-backup.service`.

Egy másolat visszaállítása:

```sh
sudo systemctl stop oasa.service
sudo mkdir /var/lib/oasa/before-restore
sudo sh -c 'mv /var/lib/oasa/data.db* /var/lib/oasa/before-restore/'
sudo install -o oasa -g oasa -m 0600 \
  /var/lib/oasa/local-backups/oasa-ÉÉÉÉHHNNTÓÓPPMMZ.db /var/lib/oasa/data.db
sudo systemctl start oasa.service
```

A másolat elkészülte után mentett adatok hiányozni fognak az adatbázisból.

### Figyelés

A `GET /healthz` bejelentkezés nélkül, részletek nélkül válaszol: `200 ok`,
vagy `503 unhealthy`, ha az adatbázis nem olvasható, hiányzik az FFmpeg vagy
az ffprobe, kevés a szabad lemezterület, vagy egy állomás, amelynek rögzítenie
kellene, semmit sem ad. A választ 15 másodpercig újra felhasználja. Állítson
be egy elérhetőségfigyelőt a `https://az-ön-gépe/healthz` címre: az azt is
észreveszi, ha maga a kiszolgáló állt le, amit az OASA saját riasztása nem
tud. Az OASA felvételekről, lemezterületről és mentésekről szóló riasztásaihoz
állítsa be az `OASA_TELEGRAM_ALERT_CHATS` értéket.

Az `oasa version` parancs, a napló indulási sora és az `/api/health` `version`
mezője megadja, melyik commit fut (a Git-előzmények nélkül épített
konténerképnél `unknown`).

### Hitelesítő adatok és első belépés

Ha az `install.sh` üres adattárra települ `--env-file` nélkül, egyszeri
véletlen adminisztrátort generál az `/etc/oasa/oasa.env` fájlba (`0640`
jogosultság, `root:oasa` tulajdonos). Megtekintése:

```sh
sudo grep OASA_ADMIN /etc/oasa/oasa.env
```

A csak loopback címen figyelő webes felület másik gépről SSH-alagúton érhető
el:

```sh
ssh -N -L 8000:127.0.0.1:8000 root@SZERVER
```

Ezután nyissa meg a `http://127.0.0.1:8000/` címet. Az első bejelentkezés után
változtassa meg a jelszót a felületen, és törölje az `OASA_ADMIN_ID` és
`OASA_ADMIN_PASSWORD` sorokat az `/etc/oasa/oasa.env` fájlból. További
beállítások az `/etc/oasa/oasa.env` fájlba kerülnek, utána `sudo systemctl restart oasa`.

Ha másnak is ad belépést rendszergazdai jog nélkül (megtekinthet, lejátszhat és
letölthet, de semmit sem módosíthat, törölhet vagy tehet közzé), állítsa le a
szolgáltatást, és futtassa az `oasa add-user` parancsot a szolgáltatás
felhasználójaként az `OASA_STORAGE`, `OASA_USER_ID` (pontosan 16 karakter) és
`OASA_USER_PASSWORD` (12–1024 bájt) környezeti változókkal. A jelszavát a
felületen megváltoztathatja, az azonosítóját nem. Az `oasa remove-user` az `OASA_STORAGE` és az
`OASA_USER_ID` változóval visszavonja a belépést; az azonosító ezután nem
használható újra. Mindkettő bekerül a műveleti naplóba, és egyik sem
módosít rendszergazdát.

### Saját azonosítók és kulcsok megadása telepítéskor

Az `install.sh` sosem írja felül a meglévő `/etc/oasa/oasa.env` fájlt. Ha saját
kezdeti adminisztrátorral (`OASA_ADMIN_ID` **pontosan 16 karakter**,
`OASA_ADMIN_PASSWORD` legalább 12 bájt) és integrációs kulcsokkal szeretne
telepíteni, használja a `--env-file sajat.env` kapcsolót (vagy hozza létre
előre a `0640`-es `/etc/oasa/oasa.env` fájlt):

```sh
cat <<'EOF' > sajat.env
OASA_STORAGE=/var/lib/oasa
OASA_LISTEN=127.0.0.1:8000
OASA_LANGUAGE=hu
OASA_SECURE_COOKIES=false
OASA_ADMIN_ID=<16-karakteres-id>
OASA_ADMIN_PASSWORD=<legalabb-12-bajtos-jelszo>
OASA_TELEGRAM_TOKEN=<bot-token>
OASA_TELEGRAM_MODE=polling
OASA_TELEGRAM_USERS=<telegram-user-id>
OASA_TELEGRAM_CHATS=<telegram-chat-id>
OASA_TELEGRAM_ADMINS=<telegram-admin-id>
OASA_ARCHIVE_ACCESS_KEY=<ia-s3-access-key>
OASA_ARCHIVE_SECRET_KEY=<ia-s3-secret-key>
OASA_WORKERS_AI_ACCOUNT=<cf-account-id>
OASA_WORKERS_AI_TOKEN=<cf-api-token>
EOF
sudo ./install.sh --install-deps --language hu --env-file sajat.env -y
```

Ha nem szeretné, hogy a webes felület felülírja a környezetből adott
beállításokat, sorolja fel a kulcsokat az `OASA_LOCKED_SETTINGS` változóban
(vesszővel elválasztva).

### Cloudflare tokenek

A `cf` vagy `wrangler` OAuth belépéssel nem hozható létre tartós token. A
Workers AI vagy az R2 közvetlen bekötéséhez hozzon létre egy jogosult API
tokent (Workers AI read/run) és R2 S3 API kulcspárt a Cloudflare vezérlőpulton
(**R2 → Manage API tokens**), majd írja be az `/etc/oasa/oasa.env` fájlba.

### HTTPS reverse proxy (Caddy)

Távoli HTTPS-eléréshez és Telegram webhookokhoz tegyen reverse proxyt a
`127.0.0.1:8000` elé:

```caddyfile
example.com {
    reverse_proxy 127.0.0.1:8000
}
```

majd állítsa be az `/etc/oasa/oasa.env` fájlban (vagy a beállítások oldalán):

```sh
OASA_SECURE_COOKIES=true
OASA_TRUSTED_PROXIES=127.0.0.1
```

Az `OASA_TRUSTED_PROXIES` nélkül minden látogató a proxy címével számít, így
egy idegen percenként öt sikertelen belépéssel a perc leteltéig mindenkit
kizárhat a belépésből. A beállítással az OASA az `X-Forwarded-For` fejlécből
veszi a látogató címét, amelyet a Caddy magától beállít: jobbról az első olyan
cím számít, amely nem megbízható proxyé. Legfeljebb 16 IP-cím vagy
CIDR-tartomány adható meg, vesszővel elválasztva; az összes címet lefedő
tartományt (`/0`) az OASA elutasítja, és más féltől érkező kérésnél a fejlécet
figyelmen kívül hagyja. Csak olyan proxyt adjon meg, amely az általa látott
címet hozzáfűzi ehhez a fejléchez, és soha ne olyan tartományt, ahonnan
látogatók is csatlakozhatnak, mert ők így megválaszthatnák, melyik cím
számítson. Üresen (ez az alapértelmezés) a csatlakozó cím számít.

### Napi cím-szövegfájlok (TXT)

Lemezre (`<OASA_STORAGE>/recordings/<slug>/metadata/YYYY-MM-DD.txt`) csak a
csak-címeket rögzítő (`capture=metadata`) állomások írnak fájlt. A hangot
rögzítő állomásoknál ugyanaz a napi TXT fájl (`csak műsorlista` vagy
`időbélyegekkel`) igény szerint tölthető le az **Archívum → A nap címei
szövegfájlként** részről, illetve Telegramon a `/metalog` paranccsal.

Korlátok: csak Linux systemd-vel; fejlesztés közben könyvtárba telepítéssel
és a telepített program elindításával teszteltük, valódi rendszertelepítéssel
nem.

## Fordítás és helyi indítás

A fordításhoz Go 1.24, C fordító és CGO szükséges (`go-sqlite3`).
Futtatáskor az FFmpeg és az ffprobe is szükséges, az alkalmazás nem igényel
Python-futtatókörnyezetet. Az MP3 és Opus használatához az FFmpeg megfelelő
`libmp3lame` és `libopus` kódolói szükségesek. A fordítás és a tesztek Linuxon
futottak; más operációs rendszer vagy architektúra nincs igazolva. A CGO
miatt a lefordított bináris a célrendszer C-futtatókörnyezetétől és
architektúrájától függhet.

```sh
CGO_ENABLED=1 go build -o oasa ./cmd/oasa
go build -o oasa-frontend ./cmd/oasa-frontend
```

Új, **üres**, védett adattárhoz állítsa be az `OASA_STORAGE` abszolút
könyvtárat, az `OASA_ADMIN_ID` pontosan 16 karakteres azonosítót és az
`OASA_ADMIN_PASSWORD` legalább 12 bájtos, egyedi jelszót egy védett
folyamatkörnyezetben, majd indítsa a `./oasa` programot. Nincs beépített
alapértelmezett jelszó. Ne írja a titkokat verziókezelésbe vagy chatbe.
Az alapértelmezett cím `127.0.0.1:8000`; az `OASA_LISTEN` jelenleg csak
loopback címet fogad. A médiaeszközök az `OASA_FFMPEG` és `OASA_FFPROBE`
változóval választhatók.

Az `OASA_AUTOSTART=false` csak a régi állomások induláskori automatikus
kiválasztását tiltja; a korábban tartósan mentett indítási kérések ettől
függetlenül újraindulnak. Új állomás létrehozása nem indít rögzítést.
Az állomások beállításai szerkeszthetők, az állandó azonosítójuk nem; a
futó felvétel a következő indításakor veszi át a módosításokat.
Ne használjon élő adattárat próbához.

### Fejlesztői ellenőrzés

A [Go gate](../.github/workflows/gate.yml) pull requesteknél és a `main`
ágra küldött pushoknál fut Ubuntu 24.04-en, stabil Go-val, CGO-val,
C fordítóval, FFmpeg/ffprobe-bal és Node.js-szel. A Go-modulok és a fordítás
eredményei a `go.sum` alapján gyorsítótárazódnak. Az azonos ref korábbi
futását az új megszakítja. Tesztparancsonként 45 perc, a teljes feladatra
180 perc az időkorlát.

Ugyanez helyben, a tároló gyökeréből, a fenti eszközök telepítése után:

```sh
set -eu
export CGO_ENABLED=1
export TMPDIR="$PWD/.tmp"
mkdir -p "$TMPDIR"
files=$(gofmt -l ./cmd ./internal)
if [ -n "$files" ]; then
  printf '%s\n' "$files"
  exit 1
fi
go build ./...
go vet ./...
go run honnef.co/go/tools/cmd/staticcheck@v0.8.2 -checks 'SA*,U1000' ./...
go test -timeout 45m ./...
go test -timeout 45m -tags sqlite_fts5 ./internal/server/...
go build -tags sqlite_fts5 ./...
for f in internal/server/web/*.js; do
  node --check "$f"
done
go test -race -timeout 45m $(go list ./... | grep -vE '/internal/(server|installer)$')
```

A tesztek ideiglenes adattárakat és helyi mintákat használnak, nem élő
archívumot. Az `OASA_TEST_S3_ENDPOINT`, `OASA_TEST_FTP_URL` és
`OASA_UPDATE_GOLDEN` maradjon beállítatlan: a valódi szolgáltatások tesztjei
és a referenciafájlok frissítése nem része a CI-nak. Hitelesítő adatok és
felhős szolgáltatások nem szükségesek. A tesztkimenet nincs szűrve, így a
hibakód és a hiba részletei megmaradnak. A `.tmp` eldobható helyi
tesztfájlokat tárol.

Külön, legfeljebb 25 perces böngészős job fut Node.js 22-vel, Playwright
1.65.2-vel és a hozzá tartozó Chromiummal, kifejezetten telepített
rendszerfüggőségekkel. Csak a `TestBrowser` kezdetű teszteket futtatja
`OASA_BROWSER_TEST=1` mellett, 15 perces tesztidőkorláttal,
nem ismétli meg a teljes tesztkészletet. A `TestBrowserArchivePlaybackAndSharing`
smoke teszt angolul, majd magyarul
fut: be- és kijelentkezés, beállítások megőrzése,
állomásszerkesztés, archív idővonal, szegmenseken átívelő lejátszás,
számhatárok, részletkészítés és megosztás, letöltés és időzónák. A többi teszt a
felület egyes részeit ellenőrzi angolul.
Az alkalmazás csak loopback címen figyel, szintetikus hangot és ideiglenes
adatbázist használ véletlen jelszóval; a böngésző nem kérhet le külső címet.
Böngészőprofil, felvétel és hitelesítő adat nem kerül a feltöltött
eredmények közé.

Helyben telepítse globálisan a Playwright 1.65.2-t, és használja a
`/usr/bin/brave` böngészőt, vagy a `PLAYWRIGHT_EXECUTABLE_PATH` változóban
adjon meg egy kifejezetten telepített, kompatibilis Chromiumot:

```sh
OASA_BROWSER_TEST=1 go test -count=1 -timeout 15m \
  -run '^TestBrowser' -v ./internal/server/...
```

A Chromium ideiglenes socketútvonalának rövidnek kell lennie; hosszú
munkakönyvtárnál a `TMPDIR` mutasson a `.tmp` könyvtár rövid szimbolikus
hivatkozására.

### Nyelv

A webes felület, a Telegram-bot és az üzemeltetői riasztások alapértelmezett
nyelve az angol. Az `OASA_LANGUAGE` beállítás mindháromnál más nyelvet tehet
alapértelmezetté:

| Kód | Nyelv | Kód | Nyelv |
|---|---|---|---|
| `en` | angol | `it` | olasz |
| `hu` | magyar | `pl` | lengyel |
| `cs` | cseh | `ro` | román |
| `de` | német | `sk` | szlovák |
| `es` | spanyol | `ru` | orosz |
| `fr` | francia | `uk` | ukrán |

A webes felület fejlécében minden felhasználó maga is válthat nyelvet; a
választást csak az adott böngésző jegyzi meg. Az útmutatók angolul és magyarul
olvashatók. Az angol és a magyar kivételével a szövegek gépi fordítások,
amelyeket anyanyelvi beszélő még nem ellenőrzött; a javításokat az
`internal/i18n/KÓD.json` fájlokba várjuk. Minden ilyen fájlban ugyanazok a
szövegek vannak; egy új nyelvhez a saját fájlja, egy sor a `Languages` listában
(`internal/i18n/i18n.go`), egy elem az oldal nyelvlistájában és a kódja az
`install.sh` fájlban szükséges; a tesztek megmondják, mi hiányzik. Az API
hibaüzenetei mindig angolok (a webes felület fordítja le őket
megjelenítéskor), és a szervernapló is angol marad. A korábban mentett
adatok megtartják eredeti nyelvüket: például egy korábbi verzió által
tárolt hibaüzenet magyar marad.

### Webes felület

A menü öt oldalt tartalmaz; telefonon a képernyő alján van. A cím megnevezi az
oldalt (`#listen`, `#setup-telegram`), így a könyvjelzők és a Vissza gomb is
működnek.

- Az **Állomások** oldal minden állomást a mai nap sávjával mutat: a kitöltött
  rész felvétel (a halványabb vége az éppen készülő fájllal lesz kész), a vékony
  vonal azt jelzi, hogy érkeztek címek. A sávra kattintva onnan indul a
  lejátszás. A lista „Hangot rögzít” és „Nem ment hangot” csoportra oszlik; a
  **Felvétel** és a **Leállítás** azonnal hat, és a Felvétel a csak címeket
  gyűjtő állomást is hangrögzítésre kapcsolja. A „…” menüben az állomás
  beállításai (Szerkesztés), a címe, az átnevezés és a törlés van.
- A **Hallgatás** oldalon egy nap idővonala, a rögzített fájlok, a dalcímek, az
  átiratok és a részletek vannak. Az idővonalon húzva választható ki egy rész,
  amely lejátszható, fájlba menthető vagy feltölthető.
- A **Feltöltések** oldal megmutatja, mi töltődik fel éppen, állomásonként be- és
  kikapcsolja az automatikus feltöltést, és felsorolja a befejezett napokat és
  a feltöltéseket.
- A **Keresés** oldalon a statisztika is megtalálható.
- A **Beállítások** oldalon csoportokban vannak a beállítások, a belépési adatok,
  valamint a tárhely, a mentések, a műsorújságok, a figyelt szerverek és az
  archívum eszközei. A beírt módosításokat az oldal számolja, amíg el nem menti
  vagy vissza nem vonja őket; lásd [Beállítások oldal](#beállítások-oldal).

A feltöltés állapota minden oldalon látható: nincs feltöltés (a következő
automatikus feltöltéssel), várakozik, folyamatban van az elküldött rész
százalékával, szünetel vagy sikertelen. A százalék a hálózatnak átadott
bájtokat számolja; az Archive.org feldolgozása és az ellenőrzés ezután
következik (lásd [Feltöltési áttekintés](#feltöltési-áttekintés)).

Ezeket a választásokat a böngésző őrzi meg, és csak abban a böngészőben
érvényesek: a fejlécben a nyelvet és a színeket (Automatikus, amely az eszközt
követi, Világos vagy Sötét), azt, hogy melyik időzónában jelennek meg és
adhatók meg az idők (lásd
[Az állomás időzónája és helye](#az-állomás-időzónája-és-helye)), valamint a
lejátszó sebességét (0,75-, 1-, 1,25-, 1,5- vagy 2-szeres) és hangerejét.

A felület
semmit sem tölt be más szerverről; a betűtípusa (Atkinson Hyperlegible Next,
SIL Open Font License) a program része.

### Beállítások oldal

Az adminok minden futásidejű beállítást a **Beállítások** alatt találnak,
csoportokban. Az itt mentett érték felülírja a környezetet (`oasa.env`). Minden
beállításnál látszik a neve és a kulcsa, a mezője, a megengedett tartomány és
az alapértelmezés, valamint a súgója. Címke jelzi, ha az értéket itt mentették,
ha a környezetből származik, ha csak a környezetben adható meg, vagy ha
alkalmazásra vár; címke nélkül az alapértelmezés érvényes.

**Beállítás keresése.** A csoportok fölötti keresőmező minden csoportban keres,
a név, a kulcs, a súgó és a csoport szerint: minden szónak szerepelnie kell, az
ékezetek nem számítanak. A mellette lévő gombok az itt mentett, a környezetből
származó és a még el nem mentett beállításokat listázzák. A megtalált
beállítások ott helyben módosíthatók. A beállítás kulcsa egyben a hivatkozása
(`#setup-OASA_LANGUAGE`), a megnyitott csoport alatti hivatkozások pedig a
részeihez vezetnek. Telefonon a csoportok listája helyett választómező van. A
finomhangoló beállítások, amíg alapértéken állnak, a „További lehetőségek” alatt
vannak összecsukva; a böngésző megjegyzi, mely csoportokban nyitotta ki őket.

**Módosítás és mentés.** Amit beír, megmarad, amíg el nem menti vagy meg nem
nyomja a Visszavonás gombot, akkor is, ha az oldal közben frissül; a mentetlen
módosítást tartalmazó csoportokat pont jelöli. Az „Alapértelmezés”, illetve a
„Környezeti érték” gomb azt az értéket írja be, amely a mentett nélkül érvényes.
Ez ugyanolyan módosítás, mint a többi: a mentett értéket csak a **Beállítások
mentése** törli. Az elutasított érték a saját beállításánál jelenik meg az
okával, egyszerre több is, és semmi sem kerül mentésre, amíg mind meg nem felel.
Ha jelszó kell, az oldal elkéri. A kijelentkezés eltünteti az oldalról a
beállításokat és mindazt, amit beléjük írt. Az „Adatforgalmi és
tárhelykorlátok” csoport beállításai az
[Adatforgalom és tárhely](#adatforgalmi-és-tárhelykorlátok) panel űrlapján
módosíthatók; a lista az értéküket és az űrlapra mutató hivatkozást mutatja.

Mentéskor a teljes beállítást ugyanazokkal a szabályokkal
ellenőrizzük, mint induláskor, azt is, hogy a megadott programok és
modellfájlok léteznek-e; az **Alkalmazás most** ezután folyamaton belül
újraindítja a workert (a felvételek néhány másodpercre megállnak, majd
folytatódnak; a bejelentkezés megmarad). Ez csak addig látszik, amíg egy mentett
érték eltér attól, amelyet a futó program használ, így az érték visszaállítása
után nincs mit alkalmazni. A korlátok és az `OASA_TRACK_STATS` enélkül is
érvénybe lépnek.

A következő futás csak akkor indul,
amikor az előző rögzítői és háttérmunkásai leálltak: a sima leállítás 30
másodpercet ad nekik, az újraindítás legfeljebb 90 másodpercet vár, és
naplózza, melyik munkás vagy állomás lassú, így a régi és az új munkások
sosem futnak egyszerre. A még tartó letöltések és lejátszások kapcsolata
mindkét esetben 3 másodperc után megszakad. Ha egy háttérmunkás az OASA
futása közben hibával leáll, a hiba a naplóba kerül, és a munkás 1 másodperc
és 1 perc közötti szünet után újraindul; a felvétel nem szakad meg. Ha a
mentett értékekkel az indulás valaha sikertelen, a worker csak a
környezettel indul, és az oldal, valamint a szervernapló megmutatja az okát.
Ha induláskor egy másik program zárolva tartja az adatbázist, az nem ilyen
hiba: a worker megvárja, amíg felszabadul. Ha viszont az adatkönyvtárat
egy másik futó OASA használja, a második példány hibával leáll.

- A 🔒 jelű beállításokhoz (figyelési cím, biztonságos sütik,
  programútvonalak, törlés, privát hálózati stream-keresés, külső átírás, a
  sikertelen belépések korlátja, a bejelentkezés és a megosztási linkek
  időtartama, a megbízható proxyk, minden hitelesítő adat és a Telegram
  hozzáférési listák) a jelenlegi jelszó kell. A sikertelen próbálkozások
  számlálása a módosítások alkalmazásakor sem kezdődik újra.
- A titkok (bot token, Archive.org kulcsok, API kulcsok, közös titkok) csak
  írhatók: az oldal csak azt mutatja, be vannak-e állítva; a „Megjelenítés” csak
  az éppen beírt szöveget mutatja meg. A mentett értékek,
  a titkokat is beleértve, az adatkönyvtár adatbázisában vannak; ennek
  megfelelően védje azt és a mentéseit.
- A bot token törlése kikapcsolja a Telegram-botot, akkor is, ha a token a
  környezetből származik. A többi Telegram-beállítás megmarad, de új token
  megadásáig nincs érvényben.
- A „Műsorújság” csoportban van az `OASA_EPG` (alapból be; amíg nincs forrás,
  semmi sem töltődik le), az `OASA_EPG_REFRESH` (alapból `6h`, `15m`–`168h`),
  az `OASA_EPG_DAYS_AHEAD` (alapból 2, 0–14), az `OASA_EPG_RETRY_MAX` (alapból
  `24h`, `15m`–`168h`), az `OASA_EPG_CLIP_PADDING` (alapból 0, 0–600 másodperc)
  és az `OASA_EPG_ALLOW_PRIVATE`
  (🔒). Az `OASA_SCRAPER_USER_AGENT` (a „Stream-kereső” csoportban) a
  weboldalak olvasásához használt User-Agent; lásd
  [Egyedi User-Agent](#egyedi-user-agent).
- Az `OASA_STORAGE`, az első adminisztrátor és az `OASA_LOCKED_SETTINGS` csak
  a környezetből jön. Az `OASA_LOCKED_SETTINGS` (vesszővel elválasztott
  kulcsok) a környezethez köti a megadott beállításokat, pl. felügyelt
  telepítésekben.
- Egy mentett érték egyetlen, legfeljebb 4096 bájtos sor; az `OASA_STATIONS`
  és az `OASA_SERVERS` 256 KiB lehet, importált beállításokban is.
- A környezetnek önmagában nem kell érvényesnek lennie: ha nem az, de a
  mentett értékekkel együtt igen, a worker a kettővel együtt indul. Később
  mentett, induláskor hibás értékek esetén is erre a beállításra tér vissza.
- A `GET /api/settings` minden beállítást a leírásával ad vissza (`kind`,
  `min`, `max`, `step`, `choices`, `default`), a `fallback` mezővel (a mentett
  nélkül érvényes érték, titoknál soha) és a `pending` mezővel (alkalmazásra
  vár). A `POST /api/settings` a `values`, a `reset` (kulcsok listája) és a
  `password` mezőt fogadja. Minden érték alakját és tartományát a jelszó előtt
  ellenőrzi, a teljes beállítást utána; az elutasításban `detail` van, és ha
  meghatározott beállításokra vonatkozik, `errors` is, mindegyik `setting` és
  `detail` mezőjével. A `values` és a `reset` mezőben
  egyszerre szereplő kulcsot elutasítja.

### Telegram: polling, webhook vagy serverless

Az `OASA_TELEGRAM_MODE=polling` mellett a worker maga kéri le a frissítéseket
(`getUpdates`): nem kell nyilvános cím, reverse proxy vagy webhook, és egy
frissítést csak a sorba kerülése után igazolunk a Telegramnak. `webhook`
módban (alapértelmezés, mint eddig) a Telegram az
`OASA_TELEGRAM_WEBHOOK_URL` vagy az `OASA_PUBLIC_URL` + `/telegram/webhook`
címet hívja, ami lehet ez a szerver reverse proxy mögött, a hibrid előtér vagy
egy serverless továbbító ([deploy/serverless](../deploy/serverless/README.md):
Cloudflare Workers, Vercel, Netlify, AWS Lambda, DigitalOcean Functions,
Google Cloud és Telegram Serverless). A Telegram Serverless maga kezeli a botja
webhookját, ezért az a bot nem használhat pollingot. A Beállítások → Telegram
rész mutatja a bot és a webhook állapotát, regisztrálja a webhookot és
tesztriasztást küld.

Webhook esetén a Telegram egy chat üzeneteit egyenként küldi, és mindegyiket a
visszaigazolásig ismétli. Az OASA ezért a véglegesen elutasított frissítéseket
(például sima szöveg vagy nem engedélyezett feladó) is visszaigazolja; ezek
nem kerülnek sorba. A Telegram csak hibás titok miatt küldi újra a frissítést,
vagy ha az OASA épp nem tudja eltárolni.

Az elutasított parancs feladója nem kap választ, pollingnál sem. A szervernapló
ilyenkor megadja a felhasználó és a chat azonosítóját, valamint a beállítást,
amely nem engedélyezi őket, ugyanarra a feladóra óránként legfeljebb egyszer.
Ha a bot hallgat, ott nézze meg: a Beállítások → Telegram rész nem mutatja, ha
az `OASA_TELEGRAM_USERS`, az `OASA_TELEGRAM_CHATS` vagy az
`OASA_TELEGRAM_ADMINS` hibás azonosítót tartalmaz.

Az `OASA_TELEGRAM_ADMIN_ONLY` további parancsokat tart fenn az adminoknak azokon
felül, amelyek mindig csak nekik szólnak, például `search,uploads,stream`; üresen
(ez az alapértelmezés) egyet sem. Ezek közül bármelyik megadható: `now`,
`history`, `archives`, `timeline`, `jobs`, `clips`, `days`, `day`, `metalog`,
`transcript`, `search`, `programmes`, `top`, `plays`, `usage`, `uploads`,
`stream`, `servers`, `server`, `mount` és `stations`. A még válaszra váró
parancsokra is vonatkozik, és a többi felhasználó nem kapja meg az ilyen
parancshoz vezető gombokat. A Beállítások oldalon a módosításához jelszó kell,
mint a többi hozzáférési beállításnál.

### Letöltés a boton keresztül

A bot listázni és küldeni tudja a kész részleteket és a napi archívum napjait:

- `/clips [OLDAL]` a kész részleteket listázza, oldalanként 8-at, a
  legújabbal kezdve, számozott gombokkal (`/clips 2` a második oldal).
- `/get FELADAT` egy részletet küld, például `/get go-AbC123`.
- `/days ID [OLDAL]` egy állomás archivált napjait listázza állapottal,
  rögzített idővel és kimaradásokkal; a nap gombja megnyitja a napot.
- `/day ID ÉÉÉÉ-HH-NN` a nap összefoglalóját mutatja (UTC-nap), majd elküldi
  a jegyzetfájlt és a hangot, például `/day 1 2026-12-09`. Legfeljebb 3 fájlt
  küld, átiratot és hasonlót csak akkor, ha belefér; a többi a webes felületen
  érhető el.
- `/metalog ID ÉÉÉÉ-HH-NN [tracklist|timestamps]` egy nap címeit küldi
  TXT-fájlként, az adatbázisból a választott formátumban (alapértelmezés: az
  állomás beállítása), például `/metalog 1 2026-12-09 tracklist`.

A listázást minden engedélyezett felhasználó használhatja. Az
`OASA_TELEGRAM_DOWNLOADS` dönti el, ki kap fájlt: `admins` (alapértelmezés)
esetén csak az adminok, és csak a bottal folytatott privát csevegésben;
`users` esetén minden engedélyezett felhasználó, az engedélyezett
csoportokban is; `off` esetén senki. A `/get` csak adminoknak szól, hacsak a
beállítás nem `users`; a `/day` mindig válaszol az összefoglalóval, fájlt
pedig csak akkor csatol, ha a beállítás megengedi. A beállítás módosításához
a beállítások oldalon meg kell adni a jelenlegi jelszót.

Egy fájl így érkezik:

1. Telegram-dokumentumként, ha legfeljebb `OASA_TELEGRAM_FILE_LIMIT_MB`
   méretű (alapértelmezés és egyben maximum 50, 50 000 000 bájtként számolva;
   a Telegram botoktól nagyobbat nem fogad), és a napi keret engedi.
2. Különben az Archive.org nyilvános letöltési linkje, ha az Archive.org-on
   ellenőrzött másolat van (a link a dokumentum üzenetébe is bekerül).
3. Különben egy adminnak privát csevegésben, és csak ha az `OASA_PUBLIC_URL`
   be van állítva, megosztási link, amely `OASA_SHARE_LINK_HOURS` óráig
   (alapértelmezés 24, 1–168; 🔒) érvényes. Megosztási link sosem kerül
   csoportba, mert aki látja, használhatja.
4. Különben rövid magyarázat.

A Telegram minden, a bot által küldött fájlt a saját szerverein tárol, és egy
engedélyezett csoportban minden tag látja, azok is, akik nem engedélyezett
felhasználók. Egy egész nap hangja általában jóval 50 MB fölött van (32
kbit/s-os Opus naponta kb. 345 MB), ezért a nap hangjához linkre számítson; a
jegyzetfájl mindig kicsi.

Költség: az `OASA_TELEGRAM_DAILY_FILES_MB` (alapértelmezés 1000, 0 = nincs
korlát) korlátozza a Telegramra 24 óra alatt feltöltött bájtokat; ha elfogy,
helyette linkek érkeznek. Minden elküldött fájl Telegram-fájlazonosítóját
megjegyzi, így ugyanannak a fájlnak az újraküldése (például másik
csevegésbe) nem igényel feltöltést, és nem számít bele a keretbe. Egyszerre
legfeljebb 20 fájl várhat küldésre.

Tartósság: először a válasz szövege megy el, utána egyenként a fájlok,
diszpécserütemenként egy; mindegyik legfeljebb egyszer. Ha egy küldés
kimenetele ismeretlen (például megszakadt a kapcsolat), a fájl
`delivery_uncertain` állapotba kerül, és automatikusan sosem megy el újra;
kérje újra. Ha a Telegram elutasít egy fájlt, vagy a fájl küldés előtt
megváltozott vagy eltűnt, rövid üzenet jelzi. Küldés előtt a fájlnak még
szabályos, a feljegyzett méretű fájlnak kell lennie (nem szimbolikus
linknek); az azonos méretű felülírást ugyanazon az útvonalon nem észleli. Egy
fájl küldése alatt a többi botválasz vár, fájlonként legfeljebb 10 percig. A
serverless továbbítók és a polling változatlanok.

Megosztási link most napi archívumfájlhoz is készülhet: a webes felületen a
Napi archívum → Megosztás (24 óra) gombbal (adminoknak), vagy a
`POST /api/daily-archive/files/{fileID}/share` hívással
(`{"ttl_seconds": 86400}`, 60 másodperctől 7 napig). A gomb az
`OASA_SHARE_LINK_HOURS` óraszámát mutatja, és a `ttl_seconds` nélküli kérés is
ezt kapja; a módosítás előtt készült linkek lejárata nem változik. Az ellenőrzött
Archive.org-feltöltés után helyben törölt fájl linkje az Archive.org-ra
irányít át. A „Hangrészlet készítése” rész az adminoknak felsorolja az **aktív
megosztási linkeket**, a bottal vagy az API-val készülteket is, a fájllal, a
létrehozás és a lejárat idejével és egy **Visszavonás** gombbal; csak a tokenek hashei
vannak eltárolva, ezért maga a link nem jeleníthető meg újra. Az API-hívások:
`GET /api/shares` és `DELETE /api/shares/{shareID}`. A nap újrakészítése
törli a linkjeit, a lejárt napi linkek pedig egy nappal a lejárat után
törlődnek.

Az automatikus tesztek nem a valódi Bot API-val futnak (hamis szervert
használnak): polling módban kézzel ellenőrizze, hogy egy 10 MB-os részlet
dokumentumként érkezik, hogy egy második `/get` újra a fájlazonosítót
használja, és hogy egy teljes napra a `/day` a jegyzetet dokumentumként, a
hangot linkként küldi. Ugyanazon az adatbázison újra elindított régebbi
verzió nem használja az új táblákat; a még fájlt küldő válaszok ott
befejezetlenek maradnak.

### Felhős konténerek

A [deploy/cloud](../deploy/cloud/README.md) leírja az OASA futtatását Google
Cloud Runon vagy DigitalOcean App Platformon a `Dockerfile.cloud` képpel: egy
mindig futó példány, Telegram-központú beállítás környezeti attribútumokkal,
`OASA_STATIONS`-ben megadott állomások, valamint költséghatékony, Archive.org
alapú archiválás tartós tárhely nélküli konténerekhez.

Kisebb, saját üzemeltetésű képhez a `Dockerfile.alpine` ugyanazt a rögzítőt
és előtétet Alpine Linuxra fordítja. Tartalmazza az OASA által használt
FLAC-, libmp3lame- és libopus-kodekeket, a worker 10001-es UID/GID alatt
fut, az adatbázist és felvételeket a `/data` útvonalon tartósítja, és HTTP
ellenőrzéssel figyeli az előtétet. Külön kép; a Debian-alapú
`Dockerfile.cloud` változatlan. Az összeállításhoz és futtatáshoz használjon
saját, titkos környezeti fájlt az OASA-beállításokkal és az első
adminisztrátor belépési adataival:

```sh
docker build -f Dockerfile.alpine -t oasa:alpine .
docker volume create oasa-data
docker run -d --name oasa --restart unless-stopped --stop-timeout 45 \
  --publish 127.0.0.1:8080:8080 --env-file ./oasa.env \
  --volume oasa-data:/data oasa:alpine
```

A felület csak a gazdagép loopback címén érhető el; távoli hozzáféréshez
használjon SSH-alagutat vagy külön védett reverse proxyt. A konténer
cseréjekor a mentéshez szükséges a névvel ellátott kötet. A leállítás
kíméletes: `docker stop --timeout 45 oasa`. Az egészségellenőrzés csak a
helyi webes előtét válaszát igazolja, nem bizonyítja az állomásrögzítést. A
képet helyben lefordítottuk és kipróbáltuk; konténerplatformra nem
telepítettük.

A megadott állomás a műsorújság-forrásait is megadhatja (lásd
[Műsorújság](#műsorújság-epg)), pl.
`"epg":[{"kind":"xmltv","url":"https://guide.example/guide.xml.gz","config":{"channel":"radiox.hu"}}]`.
Minden elem a `kind`, `label`, `url`, `config`, `priority`, `refresh` (pl.
`12h`), `enabled` és `user_agent` mezőt fogadja, állomásonként legfeljebb 20.
A forrásokat típus, cím és felirat (ha több forrásnál mindhárom azonos, például
felirat nélküli műsorfájloknál, a `config`) alapján párosítja; a listából kivett forrás
csak kikapcsolódik, az adásai megmaradnak. Az `<OASA_STORAGE>/epg` mappa
(XMLTV-fájlok) egyik mentésnek sem része.

Lemez nélküli konténerekhez a környezetben megadott célhelyet érdemes
adatbázis-mentéssel, induláskori visszaállítással és a helyi példányokat
törlő szegmens-tárolással együtt használni; lásd
[Biztonsági mentés és távoli tárolás](#biztonsági-mentés-és-távoli-tárolás).

### Ingyenes üzemeltetés

A [deploy/FREE-HOSTING.md](../deploy/FREE-HOSTING.md) összehasonlítja az
ingyenes lehetőségeket (ellenőrizve: 2026-12-10): Oracle Cloud Always Free
virtuális gép a rögzítőnek és a felületnek, Telegram long polling
(továbbító nélkül) vagy Cloudflare Workers a webhookokhoz, Archive.org a
nyilvános archívumnak, valamint Backblaze B2, Oracle Object Storage vagy
Cloudflare R2 a privát másolatokhoz. A rögzítő nem futhat serverless módon.
Hogy egy adást rögzíthet és archiválhat-e, az Ön felelőssége.

## Meglévő adatok és visszaállítás

A migráció előtt állítsa le a régi kiszolgálót **és minden felvevőjét**, majd
készítsen ellenőrzött mentést a teljes adattárról. SQLite WAL esetén használjon
SQLite online backupot vagy készítsen mentést az adatbázis és az összes
tartozó WAL/SHM állomány teljes leállítása után. Ellenőrizze a mentésből
történő visszaállítást. A Go változat saját zárolása nem állítja meg a Python
folyamatokat.

Meglévő felhasználó esetén a Go szolgáltatás csak külön, offline
jelszócserével engedélyezi a fiókot: az `OASA_STORAGE`,
`OASA_LEGACY_IDENTIFIER`, `OASA_LEGACY_PASSWORD` és `OASA_NEW_PASSWORD`
védett környezeti változókkal indítsa az `oasa migrate-user` parancsot.
Az új jelszó legalább 12 bájt és különbözzön a régitől. A művelet a régi
felhasználó jelszavát is módosítja. Visszalépéshez az előzetes adatbázis-
és fájlmentés szükséges. A régi adatbázis abszolút fájlutakat tartalmazhat;
más helyre másolás önmagában nem írja át ezeket. Az eredeti útvonalakat
őrizze meg, és az áthelyezést külön ellenőrizze, mielőtt a régi adatokat
eltávolítaná. Ne támaszkodjon a Go zárolásra biztonsági mentésként.

Folyamatos védelemként az OASA maga is készíthet titkosított
adatbázis-mentést, és induláskor visszaállíthatja; a felvételeket csak a
szegmensek távoli tárolásával együtt védi. Lásd
[Biztonsági mentés és távoli tárolás](#biztonsági-mentés-és-távoli-tárolás).

## Biztonsági mentés és távoli tárolás

Az OASA magától is mentheti az adatbázisát, és minden rögzített szegmenst
az indexelés után azonnal privát célhelyre másolhat. Mindkettő a
[Privát másolatok](#privát-másolatok-s3-és-ftp) alatt beállított S3 vagy FTP
célhelyet használja (`s3` vagy `ftp`); semmi sem lesz nyilvános. Állapot:
Állomások → Biztonsági mentés és távoli tárolás (adminoknak), a
`/api/health` `backup_status`, `offload_status` és `offload_pending` mezői,
a webes felület állapotsora, a `/backups` Telegram-parancs (csak adminoknak,
mint a `GET /api/backups`) és a riasztási
csevegésekbe küldött riasztások.

Egy célhely-előtagot (`OASA_S3_PREFIX` vagy az FTP-mappa) csak egy
OASA-telepítés használhat: a régi mentések törlése és az újraindexelés
mindent a sajátjának tekint a `backups/` és a `segments/` alatt. A tároló
maradjon privát; az OASA sosem állít be nyilvános ACL-t, de egy
tárolószabály ettől még nyilvánossá teheti az objektumokat.

Ezeket a funkciókat csak folyamaton belüli ál-S3 és ál-FTP szerverekkel
teszteltük, valódi szolgáltatóval nem.

### Adatbázis-mentés

| Beállítás | Alapérték | Jelentés |
|---|---|---|
| `OASA_BACKUP_DESTINATION` 🔒 | üres (ki) | `s3` vagy `ftp` |
| `OASA_BACKUP_KEY` 🔒 | – | titkosítási jelmondat, legalább 32 karakter |
| `OASA_BACKUP_INTERVAL` | `6h` | 15m és 168h között |
| `OASA_BACKUP_KEEP` 🔒 | `7` | a célhelyen megtartott mentések, 2 és 365 között |
| `OASA_BACKUP_ON_SHUTDOWN` | `true` | mentés leálláskor, lehetőség szerint |

A mentés online SQLite-pillanatkép (`VACUUM INTO`, a felvétel közben
folytatódik), gzip-pel tömörítve és AES-256-GCM-mel, 1 MiB-os darabokban
titkosítva; a kulcs az `OASA_BACKUP_KEY`-ből PBKDF2-SHA-256-tal (600 000
kör) készül. A csonkolt, átrendezett vagy módosított mentést elutasítja. A
mentés **mindig** titkosított, mert az adatbázis jelszó-hasheket, a
beállítások oldalon mentett titkos adatokat (Telegram, Archive.org, S3, FTP)
és a megosztási tokenek hasheit tartalmazza. **Ha a kulcs elvész, a
mentések használhatatlanok**: tartson róla másolatot az OASA-n kívül
(jelszókezelőben vagy a platform titoktárában). Rövid vagy üres kulccsal az
OASA nem indul el.

Az objektum neve `backups/oasa-ÉÉÉÉHHNNTÓÓPPMMZ.sqlite.gz.enc`; mellé kerül
a `backups/oasa-….config.json`, a titkos adatok nélküli beállításexport
(lásd [Beállítások exportja és importja](#beállítások-exportja-és-importja)),
amely kulcs nélkül is olvasható. A streamek és műsorforrások címe, valamint a
User-Agentek ebben is benne vannak, és szolgáltatói tokent tartalmazhatnak,
ezért a tároló maradjon privát. Feltöltés után a példányt ellenőrzi (méret
és ellenőrzőösszeg, FTP-n visszaolvasás). Változatlan adatbázist nem tölt
fel újra (a futás „változatlan, nincs feltöltve” jelzést kap). Minden
ellenőrzött mentés után az `OASA_BACKUP_KEEP` feletti legrégebbieket a
beállításexportjukkal együtt törli; más objektumhoz nem nyúl, és azt a
mentést, amelyből az adatbázist visszaállították, 24 órán át megtartja.

Mentés készül az időközönként, kérésre (Állomások → Biztonsági mentés és
távoli tárolás → Mentés most, vagy Telegram-adminoknak `/backup`) és az
OASA leállásakor (beállítás-újraindításkor nem, és akkor sem, ha az utolsó
mentés 5 percnél frissebb; legfeljebb 20 másodperc, ezért rövid leállítási
idejű platform megszakíthatja). Egy mentéshez az adatkönyvtárban nagyjából
az adatbázis kétszeresének megfelelő szabad hely kell
(`<OASA_STORAGE>/.backup`, minden induláskor kiürül); memóriában tárolt
konténer-fájlrendszeren ez a memóriából fogy. Két egymást követő sikertelen
mentés, vagy az időköz kétszeresén belül elmaradt mentés egy riasztást küld;
a helyreállás egy újabbat.

A mentés csak az adatbázist tartalmazza: címeket, állomásokat,
beállításokat, szabályokat, az archívum indexét és a feladatok állapotát. A
felvételeket csak a szegmensek távoli tárolása védi; a részletekhez, a helyi
napi fájlokhoz és a `<OASA_STORAGE>/epg` mappához (XMLTV-fájlok) napi
archívum-célhely vagy privát másolat kell, hogy túléljék a lemez elvesztését.

### Visszaállítás induláskor

Az `OASA_RESTORE_FROM` (csak környezeti változó) induláskor visszaállít:

- `s3` vagy `ftp`: a legújabb mentést;
- `s3:backups/oasa-20261210T060000Z.sqlite.gz.enc`: azt a mentést;
- `s3:config` vagy egy `.config.json` kulcs: csak a beállításokat, egy új
  adatbázisba importálva (állomások, szabályok, beállítások; előzmények
  nélkül).

Csak akkor lép működésbe, ha a `<OASA_STORAGE>/data.db` hiányzik; meglévő
adatbázist sosem cserél le. Üres `data.db`, visszaállítás közben megjelenő
adatbázis vagy adatbázis nélküli `data.db-wal` vagy `-shm` esetén az indulás
vizsgálatig leáll. A közzétételhez a tárolón hard link támogatás szükséges;
ennek hiányában a visszaállítás fájlcsere nélkül meghiúsul. A célhelyet a
környezetben kell beállítani (`OASA_S3_*` vagy `OASA_FTP_*`), és az
`OASA_BACKUP_KEY`-nek is a környezetben kell lennie, mert a mentett
beállítások a visszaállítás előtt nem érhetők el. A mentést az adattár egy
ideiglenes könyvtárában visszafejti és `PRAGMA integrity_check`-kel
ellenőrzi; a saját mentési sorát ellenőrzöttnek jelöli, felvesz egy
„visszaállítva” sort, és sorba állítja a távoli tároló újraindexelését. Csak
ezt a kész adatbázist teszi a helyére, így az előtte megszakadt visszaállítás
a következő induláskor elölről kezdődik. A csak beállításokat visszaállító
import elkülönített ideiglenes adatbázisba kerül, majd meglévő adatbázis
felülírása nélkül jelenik meg.

Ha a célhelyen nincs mentés, a naplóba írja, hogy nem talált mentést, és új
adatbázissal indul. Minden más hibát (hálózat, rossz kulcs, sérült fájl)
legfeljebb 10 percig újrapróbál, utána az indulás meghiúsul és a folyamat
kilép; amíg vannak mentések, sosem hoz létre üres adatbázist, így a későbbi
mentések sem törölhetik a jókat.

Ugyanazt az `OASA_STORAGE` útvonalat használja, mint korábban: az
adatbázisban a szegmensek útvonala abszolút (eltérés esetén figyelmeztetést
naplóz). Lemez nélküli újraindításkor elvesznek az utolsó mentés óta
rögzített ICY-metaadatok, a Telegram-állapot, a munkamenetek és a
beállításváltozások; távoli tárolással a mentés utáni felvételek az
újraindexeléssel visszakerülnek. Felhőben `OASA_BACKUP_INTERVAL=1h` ajánlott.

Az újraindexelés minden új távoli szegmenst visszaolvas, és ellenőrzi a
SHA-256 értékét és méretét, mielőtt csak távoli sort hozna létre. Ez
szolgáltatói kimenő forgalommal jár; a hiányzó, sérült vagy törléssel
ütköző objektumot jelzi, és nem indexeli. A sérült és a törléssel ütköző
objektumok számát a Biztonsági mentés és távoli tárolás rész, a nevüket a
szervernapló mutatja; miattuk az újraindexelés nem ismétlődik, ezért a
javításuk után kérjen újat. Hálózati, szolgáltatói vagy adatbázishiba után a
teljes időszakot növekvő várakozással (1 perctől 1 óráig) próbálja újra.
Távoli törlést sem végez, amíg egy indexelt szegmens az objektumra
hivatkozik.

A napi archívum megvárja ezt az újraindexelést, mielőtt bármit ütemezne vagy
összeállítana, így a már esedékes nap vagy óra nem a mentés utáni felvételek
nélkül kerül archiválásra. Legfeljebb a visszaállítás utáni 24 óráig vár,
mert egy olvashatatlan távoli objektum nyitva tartja az újraindexelést; ezután
az addig ismert felvételekkel folytatja. A később kért újraindexelés nem
tartja fel.

Kézi visszaállítás: állítsa le az OASA-t, tegye félre a `data.db`,
`data.db-wal` és `data.db-shm` fájlokat, és indítsa el egyszer
`OASA_RESTORE_FROM=s3` (vagy `s3:backups/oasa-….sqlite.gz.enc`) értékkel.

### Szegmensek távoli tárolása

| Beállítás | Alapérték | Jelentés |
|---|---|---|
| `OASA_OFFLOAD_DESTINATION` 🔒 | üres (ki) | `s3` vagy `ftp` |
| `OASA_OFFLOAD_BACKFILL` | `false` | a bekapcsolás előtt rögzített szegmenseket is feltölti |
| `OASA_OFFLOAD_DELETE_LOCAL` 🔒 | `false` | az ellenőrzött helyi példányok törlése |
| `OASA_OFFLOAD_LOCAL_KEEP` | `1h` | a szegmens vége után ennyi ideig marad helyben, 0s és 720h között |
| `OASA_OFFLOAD_CACHE` | `1GiB` | hely az újra letöltött szegmenseknek, legalább 64MiB |
| `OASA_OFFLOAD_DELETE_REMOTE` 🔒 | `false` | távoli példányok törlése kézi felvételtörlés után |

Minden lezárt vagy mentett szegmens az indexelés után azonnal, a rögzítőtől
függetlenül (hibás célhely sosem zavarja a felvételt) ide másolódik:
`segments/<slug>/ÉÉÉÉ/HH/NN/<UTC kezdet>_<ezredmásodperc>_<f|s>_<sha256>.<kit>`
(UTC napok, más időzónájú állomásoknál is). A SHA-256 előbb a helyi fájlból
készül; a példányt méret és ellenőrzőösszeg (S3) vagy visszaolvasás (FTP)
alapján ellenőrzi. Hálózati hibánál a végtelenségig újrapróbál (1 perctől 1
óráig növekvő várakozással), közben a helyi példány megmarad; a feltöltés
előtt megváltozott helyi fájl sikertelen lesz. Csak a bekapcsolás után
rögzített szegmensek kerülnek fel, hacsak nem `OASA_OFFLOAD_BACKFILL=true`,
amely az egész archívumot feltölti – ez sokáig tarthat és kérésköltséggel
jár.

Ha másik célhelyet állít be, az új szegmensek oda kerülnek. A régi célhelyre
váró szegmensek helyi példánya megmarad, a felület az „Az … célhely nincs
beállítva” üzenetet mutatja, és a feltöltés a régi beállítások visszatérése
után folytatódik. A sorban álló távoli törlések ugyanígy várnak.

`OASA_OFFLOAD_DELETE_LOCAL=true` esetén (tartós tárhely nélküli
szerverekhez) az ellenőrzött helyi példány a szegmens vége után
`OASA_OFFLOAD_LOCAL_KEEP` idővel törlődik, összeomlásbiztos lépésekben, a
távoli példány újbóli ellenőrzésével. Törlés előtt az OASA összeveti a helyi
fájl SHA-256 értékét az ellenőrzött ujjlenyomattal, és a távoli objektumot
letöltve is ellenőrzi; ez adatforgalmi és kérésköltséggel járhat. A
megváltozott helyi példány megmarad, és sikertelen állapotot kap. A példány
megmarad, amíg befejezetlen
részlet vagy átirat, Archive.org-szegmensfeltöltés, befejezetlen privát
másolat vagy a napi archívum által még el nem készített nap igényli, vagy
amíg lejátsszák vagy exportálják.

A csak távol tárolt szegmensek az idővonalon (a szegmenslista „Tárolás”
oszlopa: helyi, távoli vagy letöltve) és az indexben maradnak. Lejátszás,
részlet, napi archívum, átirat és Archive.org- vagy privát feltöltés előtt
az eredeti helyükre töltődnek vissza, eredeti ellenőrzőösszeggel és
módosítási idővel, egyszerre legfeljebb kettő. A böngészőt sosem irányítja a
tárolóhoz. A letöltött példányok az `OASA_OFFLOAD_CACHE_KEEP` (alapértelmezés
`1h`, `1m`–`720h`) letelte után vagy az `OASA_OFFLOAD_CACHE`
túllépésekor törlődnek, a távoli tárolás kikapcsolása után is, amíg van
beállított célhely. Egy részletnek vagy napi fájlnak egyszerre kell
minden szegmense, ezért futás közben túllépheti ezt a korlátot. „Nincs elég
szabad lemezterület a távoli hang letöltéséhez” hibával, letöltés nélkül leáll,
ha a szegmensek nem férnek el a lemezen, vagy ha meghaladják az
`OASA_OFFLOAD_CACHE` értékét, és `OASA_DISK_MIN_FREE` alatti szabad helyet
hagynának; szabadítson fel helyet, és próbálja újra. A régi hang lejátszása
és exportálása ezért adatforgalmi és kérésköltséggel jár a szolgáltatónál;
sok lejátszáshoz ingyenes kimenő forgalmú szolgáltató ajánlott. Az OASA-n kívül törölt
objektum csak távoli szegmense a visszaállításig lejátszhatatlan.
Linuxon a visszatöltés a felvételi gyökérre korlátozza a könyvtárhozzáférést;
az ellenőrzött példány felülírás nélküli közzétételéhez `/proc/self/fd`
szükséges. Ennek hiányában a visszatöltés hibával leáll, nem használ
nem biztonságos útvonalat. Ne helyezzen nem megbízható bind mountot a
felvételi fába; az OASA-val nem egyeztetett külső fájlmódosítások továbbra
is zavart okozhatnak.
Ha egy megszakadt eltávolítás helyi fájlja még megvan, a lejátszás távoli
célhely nélkül is helyreállíthatja az állapotát. Megszakításkor a rendszer
ezt azonnal is megpróbálja. Ha a helyi fájl hiányzik, a helyreállításhoz
beállított célhely és sikeres távoli ellenőrzés szükséges.

Ha a legrégebbi szegmens az `OASA_OFFLOAD_BACKLOG_ALERT` idejénél
(alapértelmezés `1h`, `5m`–`168h`) régebben vár a feltöltésre, vagy egy feltöltés
sikertelen, ezt a távoli tárolás állapota jelzi, és a riasztási chatek üzenetet
kapnak.

Ha a felvételek kötete egy ideig le van választva, az ezalatt esedékessé váló
szegmensek csak távoliak lesznek, bár a fájljuk a köteten megvan. Az OASA
induláskor és naponta egyszer megkeresi ezeket a fájlokat, és a változatlan
fájlt letöltött példányként kezeli: összeveti a távoli példánnyal, majd törli.
Az eltérő fájlt nem módosítja.

A megőrzési, tárhelykorlát miatti és napi helyi forráseltávolítás az
`OASA_OFFLOAD_DELETE_REMOTE=true` mellett is megtartja a távoli objektumot
és a szegmens indexét. Kifejezett kézi
felvételtörlés e beállítás mellett sorba állíthatja a távoli törlést. A
korábbi függő automatikus távoli törlések üzemeltetői ellenőrzésre várnak.

Visszaállítás után és kérésre (Újraindexelés a távoli tárhelyről,
legfeljebb 400 nappal korábbi kezdőnappal) az OASA naponként listázza a
célhelyet az utolsó ismert feltöltés napjától (vagy a visszaállítás előtti
második naptól), és a visszaállított adatbázisból hiányzó szegmensekhez
indexsorokat vesz fel a `<recordings>/<slug>/offloaded/` alatt. A mentésben
szereplő, de csak utána feltöltött szegmenseket a távoli példányukhoz köti,
ha a helyi fájljuk hiányzik; előtte mindegyiket visszaolvassa és ellenőrzi.

Az adminisztrátor által törölt felvételek újraindexeléskor nem térnek
vissza, bár a távoli példányuk `OASA_OFFLOAD_DELETE_REMOTE` nélkül megmarad;
az újraindexelés nem vonja vissza a törlést. A törlés előtti mentésből
visszaállított adatbázis nem tud a törlésről, ezért továbbra is tartalmazza
ezeket a felvételeket.

### Beállítások exportja és importja

A Beállítások → Beállítások exportálása és importálása (adminoknak), a
`/config` Telegram-parancs (adminoknak, csak privát csevegésben) és az
offline `oasa config export [--include-secrets]` és
`oasa config import FÁJL [--dry-run]` parancs JSON-dokumentumot
(`{"oasa_config":1,...}`) exportál a beállítások oldalon mentett
beállításokkal és minden állomással: beállításai, további adásfolyamai
(`parent`, `stream_label`), napi archiválási szabálya
(`rights_confirmed_at`-tel), műsorforrásai, megőrzése
(`{"days":30,"enabled":true}`) és felvételi szándéka. A `stations` tömb
változtatás nélkül használható `OASA_STATIONS`-ként. A mentett jelszavak és
kulcsok csak a jelenlegi jelszóval kérve kerülnek bele; az ilyen fájl jelölése
`"contains_secrets": true`, és a felület figyelmeztet. A streamek és a
műsorforrások címe, valamint a User-Agentek mindig benne vannak, mert a
felvételhez szükségesek. Egyes szolgáltatók hozzáférési tokent
tesznek beléjük, ezért minden exportot kezeljen bizalmasan.

A dokumentum azt is tartalmazza, amit az `OASA_STATIONS` nem, a `stations`
tömbön kívül, hogy az változatlanul használható maradjon: `observed_servers`
(a figyelt Icecast- és SHOUTcast-szerverek `OASA_SERVERS` formában) és
`station_options` állomás-azonosító (slug) szerint, ezekkel: `track_stats`
(bekapcsolás, `strip_qualifiers`, `min_seconds`, `ignore`), `transcription`
(az automatikus átiratkészítés szabálya; a napi időablak UTC-ben,
`window_start_utc` és `window_end_utc`), `llm` (automatikus napi
összefoglaló, fordítási célnyelvek, az összefoglaló nyelve, és hogy az
összefoglaló bekerül-e a jegyzetbe) és `observed_mount` (`server`, `mount` és
`title_source`: a kapcsolat egy figyelt szerver csatolási pontjával; az itt még
nem látott csatolási pont offline, amíg egy lekérdezés meg nem találja). Csak az
alapértéktől eltérő
beállítások, illetve a mentett szabályok kerülnek bele. Az állomás
User-Agentje, időzónája, helye, rögzítési módja, címfájl-formátuma,
címsorrendje és cím-kizárólistája az állomás része.

A `legacy` profilú („Állomásűrlap beállításai”) állomás a felvételi módját
is tartalmazza: `mode` (`bypass` változatlanul másolja, `transcode` átkódolja
az adást), `transcode` esetén pedig `transcode_codec` (`opus`, `mp3`, `aac`
vagy `flac`), `bitrate` (`16k`–`512k`) és, ha van megadva, `sound` (lásd
[Formátumválasztás](#formátumválasztás)). Az `OASA_STATIONS` ugyanezeket a kulcsokat
fogadja el a `"profile":"legacy"` mellett; a `sound` nélküli `transcode`
alaphelyzetbe állítja a kódoló beállításait. A `mode` nélküli, például régebbi
verzióval exportált dokumentum a meglévő állomás módját nem változtatja meg,
az új állomást pedig változatlan másolással hozza létre. A régebbi verziók az
ilyen kulcsokat tartalmazó dokumentumot elutasítják.

A csak jelszóval vagy kulccsal együtt működő beállítások anélkül kerülnek az
exportba: a bot neve, a Telegram felhasználó-, chat-, admin- és
riasztási azonosítói, az S3 címe és tárolója, az FTP címe és
felhasználóneve, a biztonsági mentés célhelye, a külső átirat-API címe és
modellje, valamint a Workers AI fiókazonosítója. Ha a titkos adatok nélküli
dokumentumot olyan kiszolgálón importálja, ahol a hozzájuk tartozó jelszó vagy
kulcs nincs megadva, ezek kimaradnak, minden más bekerül; kimarad az olyan
mentett `OASA_STATIONS` is, amely ilyen S3- vagy FTP-célhelyre másol napokat (az
állomásai úgyis benne vannak a dokumentumban). Az előnézet az értékükkel együtt
felsorolja őket, így a jelszóval vagy kulccsal együtt megadhatók a beállítások
oldalon; az `s3:config` visszaállítás a kiszolgálónaplóban nevezi meg őket.

Kimaradnak és megjelennek a listában azok a beállítások is, amelyeket az
importáló kiszolgáló csak a környezetből vesz át (`OASA_LOCKED_SETTINGS`; a
felhős és az Alpine lemezkép a figyelési címet, a biztonságos sütiket és két
belső titkot köti a környezethez).

Ugyanígy kimaradnak és megjelennek a listában azok a programok és fájlok,
amelyek az importáló kiszolgálón nem léteznek (`OASA_FFMPEG`, `OASA_FFPROBE`,
valamint az `OASA_WHISPER_CLI` az `OASA_WHISPER_MODEL` beállítással együtt),
például ha a dokumentum egy másik gépen készült, mert a következő indulás
elutasítaná őket; a kiszolgáló a sajátjait tartja meg.

Az importálás előbb előnézetet mutat (a változó beállítások, állomások,
szabályok, figyelt szerverek és állomásbeállítások), majd a jelenlegi jelszóval alkalmazható. Létrehoz és frissít;
állomást, felvételt vagy fájlt sosem töröl, és az importált műsorforrások
nem lesznek deklaráltak. A beállítások ugyanazon az ellenőrzésen mennek át,
mint a beállítások oldalon, és alkalmazásuk után lépnek érvénybe; az
ismeretlen kulcsokat elutasítja. Az importált figyelt szerverek nem lesznek
deklaráltak. Az állomásbeállításoknak létező vagy ugyanazzal az importtal
létrejövő állomásra kell vonatkozniuk; ugyanúgy ellenőrizzük őket, mint az
állomásűrlapokon, kivéve, hogy a fordítási célnyelveket nem vetjük össze az
importáló szerver `OASA_LLM_TARGETS` beállításával.

## Idővonal, rögzítés és megosztás

A felvétel egyedi futáskönyvtárba kerül, a lezárt FFmpeg-szegmenseket
ellenőrzés után indexeli. A médiaóra és a megfigyelt UTC közti eltérés vagy
hiányos helyreállítás esetén egyes fájlok index nélkül maradhatnak. Hiányos
helyreállítás után az állomások táblázata és a Telegram `/stations` parancsa a
„Hiányos felvételeket kell ellenőrizni” üzenetet mutatja, a kiszolgálónapló
pedig megnevezi a futáskönyvtárakat; a fájlok a helyükön maradnak, és a
következő indítás újra próbálkozik. Az időpontok becsült beérkezési időt
jelentenek, nem hiteles adásidőt. Szüneten át nem lehet részletet exportálni;
egy export legfeljebb 12 óra és 256 szegmens lehet.
A korábban nem indexelt, lezárásukat nem igazoló régi fájlokat a Go
helyreállítás nem indexeli találgatással; a meglévő régi indexet megőrzi.

### Részletformátumok és eredeti szegmensek

Minden részletnek („Hangrészlet készítése”) saját átalakítási beállítása
van, amelyet a feladattal együtt tárol. Az e lehetőség előtt létrehozott
feladatok pontosan úgy készülnek el, mint korábban (MP3 vagy Opus 192
kbit/s-mal, illetve FLAC).

| Formátum | Bitráták | Mintavételi frekvenciák | Csatornák | Alapérték |
| --- | --- | --- | --- | --- |
| MP3 | 64, 96, 128, 160, 192, 256, 320k | változatlan, 16, 22,05, 24, 32, 44,1, 48 kHz | változatlan, monó, sztereó | 192k |
| Opus | 24, 32, 48, 64, 96, 128, 160, 192, 256k | csak változatlan (az Opus mindig 48 kHz-en szól) | változatlan, monó, sztereó | 96k |
| FLAC (veszteségmentes) | – | változatlan, 16, 22,05, 24, 32, 44,1, 48 kHz | változatlan, monó, sztereó | – |
| Eredeti (újrakódolás nélkül) | – | változatlan | változatlan | – |

Az `OASA_CLIP_FORMAT` (`mp3`, ez az alapértelmezés, `opus`, `flac` vagy az
eredetihez `copy`) az a formátum, amely a részletűrlapon elsőként ki van
választva, és amelyet a formátumot meg nem nevező részletek kapnak: a bot `/clip`
és `/programme_clip` parancsa, a keresési találatokból készített részletek és a
`format` nélküli API-kérések. Ha a felvételek az eredeti formátumban nem
vághatók, valamint a mindig kódolt adásrészleteknél a `copy` MP3-at ad.

24 kHz-es vagy kisebb mintavételnél az MP3 legfeljebb 160k lehet, mert a
kódoló a nagyobb értéket csendben lecsökkentené. „Változatlan” mintavétel és
22,05 vagy 24 kHz-es forrás esetén a nagyobb MP3-bitrátát a kódoló hiba
nélkül csökkenti. Kettőnél több csatornás forrást „változatlan” beállításnál
MP3-hoz és Opushoz az FFmpeg lekever.

Az **Eredeti (újrakódolás nélkül)** a felvett hangot hangkeret- (csomag-)
határon vágja, és dekódolás nélkül illeszti össze, így ez a legolcsóbb
CPU-időben és a legkisebb fájl, minőségromlás nélkül. A részlet felvételi
határonként kb. 20–50 ms-mal eltérhet a választott időponttól; MP3-nál a
vágás után rövid hiba hallatszhat (bit reservoir). Feltétele, hogy minden
kiválasztott felvétel azonos fájlformátumú legyen (ezt a kéréskor
ellenőrzi), és azonos legyen a kodek, a profil, a mintavétel, a
csatornaszám és a kodekfejléc (ezt a feldolgozó ffprobe-bal ellenőrzi);
különben a részlet olyan üzenettel hiúsul meg, amely MP3, Opus vagy FLAC
választását kéri. A változatlanul nem vágható felvételeket (például WAV) a
kérés elutasítja. FLAC-felvételeket ebben a módban veszteségmentesen
dekódol és újrakódol, így a minták azonosak maradnak, és a vágás pontos. A
fájl megtartja a felvett tárolóformátumot: `.mp3`, `.aac`, `.opus`, `.ogg`
vagy `.flac`. A vágást csak az FFmpeg n9.1-gyel ellenőriztük (minden
szakaszt kimeneti oldali `-ss/-t` és streammásolás vág, mert a concat
demuxer Ogg és FLAC másolásakor figyelmen kívül hagyja a be- és kilépési
pontokat).

A részletek táblázata az összes állomás legújabb 100 részletét mutatja; ha
több van, a „Régebbi részletek” és az „Újabb részletek” gomb lapoz. A
közzététel és a privát másolat részletválasztója a megjelenített oldal kész
részleteit kínálja; a kiválasztott részlet lapozáskor is kiválasztva marad.
A `GET /api/exports?page=N` egy oldalt ad vissza a `page`,
`page_size` és `total` mezővel.

Költség: az Eredeti a legolcsóbb és a legkisebb; az Opus 96k jó, átlátszó
alapérték beszédhez és zenéhez; veszteséges stream FLAC-ja többszörösen
nagyobb az eredetinél, és nem javít a minőségen.

Az eredeti felvett szegmensek az Archívum rész szegmenstáblázatából
letölthetők (**Letöltés**), a `GET /api/timeshift/segment/{id}?download=1`
címen. A fájlnév
`<állomás-slug>_<UTC kezdet ÉÉÉÉHHNNTÓÓPPMMZ alakban>_<szegmensazonosító>.<kiterjesztés>`.
Minden bejelentkezett felhasználó letöltheti őket – ugyanők, akik eddig is
visszajátszhatták –; semmi sem válik nyilvánossá, a `/share` linkek
továbbra is csak részletekre vonatkoznak. A táblázat a kezdetet, a véget, a
hosszt, a formátumot, a méretet és az állapotot mutatja (Ellenőrizve: a Go
rögzítő lezárta; Mentett: megszakítás után helyreállítva), valamint egy
későbbi tárolási funkcióknak fenntartott Tárolás oszlopot. Az 50 ms-nál
távolabbi felvételek közé hézagsor kerül („Nincs felvétel: …”); ezen
részlet nem nyúlhat át. A részlet-, megosztási, szegmens- és
napiarchívum-letöltések kifejezett hang-`Content-Type`-ot küldenek (például
`audio/aac`, `audio/ogg`, `audio/flac`).

### Az állomás időzónája és helye

Minden állomásnak van IANA-időzónája (alapértelmezés: `UTC`), amelyet az
állomás űrlapján („Időzóna (IANA-név, a megjelenítéshez)”, a böngésző saját
időzónáját beíró gombbal), az állomás API-ban (`"timezone"`) vagy az
`OASA_STATIONS` `timezone` mezőjével lehet megadni. Csak azt változtatja meg,
hogyan **jelennek meg és hogyan adhatók meg** az idők:

- az idővonalon (szegmensek és megfigyelt címek; a cella súgója a pontos UTC
  időt mutatja), a közzéteendő szegmensek listájában, az átiratlistában és az
  állomáslista „…” menüjében;
- a lejátszás, a részlet és az átirat időmezőiben: ezekbe az állomás idejében
  kell írni, a mező alatti jelzés mutatja az időzónát és az UTC-eltolást, és a
  böngésző küldés előtt UTC-re váltja át;
- a műsorlista letöltésében: a TXT sorai így néznek ki: `2026-03-01 14:00:05
  UTC+01:00 (13:00:05 UTC) Előadó - Cím`; a CSV megtartja az oszlopait, és a
  végére `local_time` (RFC3339 eltolással) és `time_zone` oszlop kerül;
- a napi jegyzetfájlokban és az Archive.org-leírásokban (állomásidő az
  UTC-eltolással, `+1d`/`-1d` jelöléssel, ha másik naptári napra esik, és UTC);
- a Telegram `/now` („Ekkor óta: …”), `/history` és `/archives` válaszában,
  valamint a sorba állított `/clip` „Időtartomány” sorában.

UTC marad: az adatbázis, minden API-időbélyeg, az idővonal napszűrője („Nap
(UTC)”), a napi archívum napjai (UTC éjféltől éjfélig, így egy budapesti
állomás napja télen helyi idő szerint 01:00-tól 01:00-ig tart), az elemnevek
(`PREFIX-YYYYMMDD`) és a napok címe (`… (UTC)`). Az UTC-s állomások
jegyzetei és leírásai bájtra azonosak maradnak.

A Hallgatás oldal „Idők megjelenítése és megadása” választója böngészőnként
vált az állomásidő, az UTC és az eszköz időzónája között; a választást csak az
adott böngésző
jegyzi meg. A nyári/téli óraátállítás miatt nem létező (az óra előreáll) vagy
kétszer előforduló (az óra visszaáll) helyi időt a program nem találgatja,
hanem magyarázattal elutasítja: váltson UTC-re, vagy a Telegramon adjon meg
eltolással ellátott RFC3339 időt (a válasz mindkét lehetőséget felsorolja). A
kiegészítő streamek az állomásuk időzónáját kapják, és követik annak későbbi
változását is. Az időzónák számmal írt eltolásként jelennek meg
(`UTC+01:00`), sosem rövidítésként.

Az időzóna-adatbázis be van építve a programba (Go `time/tzdata`, kb. 450 KB),
így a `/usr/share/zoneinfo` nélküli konténerekben is működik; ha van
rendszeradatbázis, az élvez elsőbbséget. A böngésző a saját adatbázisát
használja (`Intl`); egy nemrég módosított szabályú időzónánál a kettő egy
órával eltérhet, ilyenkor a kiszolgáló által írt szövegek a mérvadók. Ha a
böngésző nem ismer egy időzónát, értesítéssel UTC-t mutat. A tárolt, de már
be nem tölthető időzóna helyett naplóbejegyzéssel UTC érvényes. A már
elkészült napok megtartják a jegyzetüket és leírásukat; egy helyi nap
újrapróbálásával az új időzónában készül el újra, a már feltöltött
Archive.org-elemek nem változnak.

**Hely.** Az állomás űrlapjának „Hely” mezői rögzítik, honnan sugároz az
állomás: szabad szöveges helynév (legfeljebb 200 karakter, pl. „Budapest”),
ISO 3166-1 alpha-2 országkód (`HU`, nagybetűvel tárolva) és opcionális
koordináták (szélesség −90…90, hosszúság −180…180; mindkettő vagy egyik sem).
Az API mezője `"location": {"name", "country", "lat", "lon"}`; elhagyva a
jelenlegi érték marad, `{}` törli. A hely nem titkos: minden bejelentkezett
felhasználó látja az állomáslistában és a `GET /api/stations` válaszában, a
Telegram `/stations` pedig a név után mutatja. Ha meg van adva, a napi jegyzet
és a nap Archive.org-leírása `Location:` sort kap, az Archive.org napi elemei,
a közzétett részletek és szegmensek pedig `coverage` („Budapest, HU”),
`station-location`, `station-country` és koordinátákkal `station-latitude` és
`station-longitude` metaadatot. A részletekhez nem készül jegyzetfájl, így
náluk más nem változik. Hely nélkül a jegyzet, a leírás és a metaadat
változatlan. Az új kiegészítő stream hozzáadáskor átveszi az állomása helyét.
A helyet a feltöltés indulásakor olvassa be a program, így a módosítás a
későbbi feltöltésekre vonatkozik, a már feltöltött elemekre nem. Ezeket a
metaadatmezőket csak helyi utánzattal teszteltük, a valódi Archive.org-gal
nem.

Az `OASA_STATIONS`-ben a `timezone` és a `location` a többi mezőhöz hasonlóan
deklaratív: minden indításkor érvényesül, elhagyásuk pedig UTC-re és hely
nélkülire állítja vissza az állomást. A régebbi programverziók elutasítják az
ilyen mezőket tartalmazó `OASA_STATIONS` értéket.

### Vizuális idővonal

A Hallgatás oldalon napsáv látható a rögzített fájlok fölött. Állomás vagy nap
választásakor magától betöltődik; az **Idővonal betöltése** újra beolvassa. A sávot maga az oldal rajzolja SVG-ként, külső
könyvtár nélkül.
A fájlok és a címek melletti **Lejátszás** gomb azonnal elindítja a
lejátszást, mintha a sávon arra az időpontra kattintanál; a lejátszó minden
oldal alján megmarad.

Kiválasztott résznél a **Mentés fájlba** kitölti a részlet űrlapját, a **Feltöltés
az Archive.org-ra** pedig ablakot nyit a formátummal (ahogy a felvétel készült,
Opus, MP3 vagy FLAC), a címmel, az elemazonosítóval és a jogok
megerősítésével. A feltöltést a szerver állítja sorba, amikor a rész elkészült,
akkor is, ha addigra a böngészőt bezárták; az el nem készíthető rész soha nem
töltődik fel. Az API-ban ez a `POST /api/exports/slice` kérés `publish` objektuma
(`item_id`, `title`, `description`, `rights_confirmed`).

Amit mutat:

| Sáv / jel | Jelentés |
| --- | --- |
| Tömör zöldeskék | Rögzített hang |
| Átlós csíkok | Mentett felvétel (egy megszakadt futás vége) |
| Sraffozott szürke | Kimaradás: nem készült felvétel |
| Világos zöldeskék | Még rögzítés alatt, még nincs indexelve; még nem játszható le |
| Címek sáv | Megfigyelt címek, csak ahol a címkapcsolat ellenőrzött volt; egy cím a következő váltásig vagy az ellenőrzött lefedettség végéig tart. Az ezen kívül látott címek csak szaggatott jelek |
| Műsorújság sáv | Csak akkor látszik, ha a válaszban van műsoradat (EPG) |
| Narancs terület | A kijelölés |
| Sötét vonal | A lejátszási pozíció |

A kimaradások a napi archívum szabályát követik: az 50 ms-nál közelebbi
felvételek folytonosnak számítanak. Az egy képpontnál rövidebb kimaradások
is egy képpont szélesen látszanak, így sok apró kimaradás zajosnak tűnhet; a
pontos számot az összegző sor adja. Az állapot sosem csak a színen múlik
(csíkozás és sraffozás), a színek követik a világos és sötét módot, a
Windows nagy kontrasztú módja pedig a rendszerszíneket használja.

Egér és érintés: a kattintás az adott pillanattól játszik le (kimaradásban a
következő felvételtől; a még rögzítés alatt álló részben egy üzenet
elmagyarázza, miért nem lehet). Húzással tartomány jelölhető ki; egy
kijelölésszél 6 képpontos környezetéből húzva az a szél mozdul. A szélek
6 képponton belül a címváltásokhoz és a felvételek széleihez illeszkednek; a
Shift lenyomva tartása kikapcsolja ezt. Az Esc megszakítja a húzást. Az
egérgörgőt nem fogja el a sáv, és érintőképernyőn a függőleges görgetés
működik.

Billentyűzet (a sáv egyetlen fókuszálható csúszka, és minden művelet gombbal
is elérhető):

| Billentyű | Művelet |
| --- | --- |
| Bal / Jobb nyíl | A látható szakasz kb. 1/120-ával (1 mp – 5 perc) mozgat; Shifttel ×10 |
| Page Up / Page Down | A látható szakasz 1/12-ével mozgat |
| Home / End | Az ablak eleje / vége |
| Enter, szóköz | Lejátszás a kurzortól |
| S, E | A kijelölés kezdete / vége |
| + vagy =, − vagy _, 0 | Nagyítás, kicsinyítés, egész nap |
| [ és ] | Előző / következő változás (felvételszél vagy címváltás) |
| Esc | Húzás megszakítása, vagy az S-sel megadott, vég nélküli kezdet törlése |

A nagyítási szintek: egész nap, 6 óra, 3 óra, 1 óra, 15 perc és 5 perc; a
nézet közepe sorrendben a billentyűzetkurzor, a lejátszási pozíció, a
kijelölés vagy a nap közepe. Nagyításkor egy vékony áttekintő csík mutatja az
egész napot; rákattintva a nézet oda ugrik. A **Korábban** és **Később** fél
nézetnyit lép.

A kijelölés kitölti a részlet kezdetét és végét, valamint a lejátszás
kezdetét. Az átirat tartományát is kitölti, ha legfeljebb 4 órás, egész
másodpercekre kiterjesztve (az átiratmezők egész másodpercet fogadnak), de a
felvétel szélén túl nem; a
hosszabb kijelölés ezt nem változtatja, és ezt jelzi is. A részlet idejének
kézi módosítása vagy a címlista Kezdet/Vég gombja a sávon is áthelyezi a
kijelölést. A kimaradáson átnyúló vagy 12 óránál hosszabb kijelölés a sávon
megengedett, de jelölve van: ilyen részletet a szerver elutasít.

A sáv idői ugyanabban a zónában látszanak, mint az oldal többi része: az
állomás időzónájában, vagy UTC-ben, illetve az eszköz időzónájában, ha az **Idők
megjelenítése és megadása** erre van állítva. Maga a nap mindig az UTC-nap.
Amíg a kiválasztott nap
még tart és a lap látható, a sáv 60 másodpercenként újratölt (a háttérből
visszatérve vagy sikertelen újratöltés után egy percen belül). Minden
újratöltés az állomás teljes szegmensindexét olvassa (ahogy az **Idővonal
betöltése** eddig is), így nagyon hosszú megőrzésnél többe kerül.

A még rögzítés alatt állónak mutatott rész becslés: ha a rögzítő éppen
rögzít, ez az utolsó indexelt felvételtől (de legfeljebb két szegmenshossznyit
visszamenőleg) mostanáig tart. Újracsatlakozás után rövid ideig lefedhet
néhány percet, amely végül kimaradásnak bizonyul.

API: a `GET /api/timeshift/timeline` a `station_id` mellett vagy
`date=ÉÉÉÉ-HH-NN` (UTC-nap), vagy `from` és `to` (RFC3339, együtt, a `to` a
`from` után, legfeljebb 49 óra különbséggel) paramétert fogad. Hibánál 400 a
válasz `Invalid date`, `Invalid time range` vagy `The time range can be at
most 49 hours` üzenettel. Ablak nélkül a válasz változatlan. Ablakkal ezeket
is tartalmazza: `window`, `bands` (`start`, `end`, `kind`: `recorded` vagy
`salvaged`), `gaps`, `pending` (vagy null), `recorded_sec`,
`metadata_coverage` (legfeljebb 2000, `metadata_coverage_truncated`),
`track_before` (az ablak kezdetekor szóló ellenőrzött cím vagy null), `now`
és `recording`. Minden idő UTC. A még rögzítés alatti rész kimaradásként és
`pending`-ként is szerepel.

Linkek: a `/?station=ID&date=ÉÉÉÉ-HH-NN&t=RFC3339` megnyitja az állomást,
betölti a napot, és a kurzort meg a lejátszás kezdetét az adott pillanatra
állítja lejátszás nélkül. A Telegram `/timeline` ilyen linket ad, ha az
`OASA_PUBLIC_URL` be van állítva.

### Stream-cím keresése

Az állomásűrlap „Stream keresése” mezője két módon segít megtalálni a
rögzíthető címet; az eredményt a **Használat** gomb csak beírja az űrlapba,
menteni külön kell.

- **Weboldal átvizsgálása**: a megadott állomásoldalon `audio`/`source`
  elemeket, hivatkozásokat, beágyazott lejátszóbeállításokat, legfeljebb három
  beágyazott lejátszót (`iframe`) és négy lejátszó-szkriptet keres. A PLS/M3U
  listákat kibontja, a HLS címet felismeri. Ha a cím maga stream vagy lista,
  azt ellenőrzi. A lejátszók adatattribútumait (például `data-src-hd`,
  `data-stream`) stream-címnek tekinti, és az állapot- vagy „most szól” címben
  megnevezett csatolási pontot (`mount=%2Flive.mp3`) kipróbálja az oldal által
  használt stream-szerveren. Ha az oldalon nincs működő stream, egy szint
  mélységig elolvas legfeljebb két hivatkozott webes lejátszó- vagy
  „Hallgasson” oldalt (ugyanazon a webhelyen, vagy amelynek címe
  lejátszóra/hallgatásra utal; a weboldallal válaszoló `/listen/` vagy
  `/live/` hivatkozás is ide tartozik), legfeljebb három további saját
  szkriptet, legfeljebb négy állomás-API-címet, amelyet egy szkript API-alapcím
  beállításából (például `RestApiUrl="https://api.example:5002"`) és ugyanabban
  a szkriptben leírt API-útvonalból (`"/api/v1.0/radio/items/get"`) állít
  össze, valamint a talált JSON állapotválaszokat; az így talált JSON
  válaszokat még egyszer elolvassa. Minden kérésre ugyanazok a
  címellenőrzések vonatkoznak. A futás közben darabokból összerakott
  API-útvonalat továbbra sem látja; ezt csak helyi tesztadatokkal
  ellenőriztük, az élő műsorszolgáltatói oldalakon nem.
- **Keresés címtárakban**: a nevet elküldi a radio-browser.info nyilvános
  API-jának és az rcast.net keresőjének. A találatok sorrendje a név
  egyezésétől és – ugyanannak az állomásnak a weboldal-átvizsgálása után – az
  átvizsgált webhelytől függ: előre kerülnek azok, amelyeknek honlapja vagy
  streamje ezen a domainen van, majd az országkódos domain országa és az oldal
  nyelve számít. Az átvizsgált webhelyet csak addig veszi figyelembe, amíg
  ugyanaz az állomás van nyitva az űrlapon, és csak akkor, ha a keresés erre a
  webhelyre vonatkozik (a név hasonlít a domainre, vagy egy címtár talált rajta
  streamet); ezt az eredmény jelzi. A nem kapcsolódó találatokat elhagyja, ha
  elég kapcsolódó van. Ha keresőszövegként webcímet vagy domaint ad meg
  (például `kissfm.ua`, `www.hit.fm` vagy `https://hit.fm/`), az oldal címében
  szereplő névre, ennek hiányában a domain nevére keres; üres eredményű
  átvizsgálás után a „Keresés a címtárakban ehhez a webhelyhez” gomb ezt
  teszi. A pontot és nagybetűt tartalmazó nevet, például `Hit.FM` vagy
  `Radio.Record`, névként keresi; ilyen webhelyhez kisbetűvel vagy webcímként
  adja meg. Az FMSTREAM és a Streaming Radio
  Directories lista csak hivatkozásként jelenik meg, a saját böngészőben
  nyílik meg; ezeket a program nem olvassa (az FMSTREAM a címeket saját
  szkriptből tölti, nem az oldalba írja).
- **onlinestream.live** (magyar címtár, alapértelmezés szerint bekapcsolva):
  egy keresési oldalt (`main.cgi`) olvas be, abból legfeljebb 20 csatornát
  vesz, és csatornánként beolvassa a `play.m3u` lejátszási listát (az oldal
  saját `s=` tokenjével), egyszerre legfeljebb négyet, hogy megkapja az
  eredeti stream-címet; a streameket ezután a többi jelölthöz hasonlóan
  ellenőrzi. Minden jelöltnél látszik az állomás, a csatorna száma és
  neve (például SQ, HQ, LQ, Hi-Fi), a címtár szerinti formátum, bitráta,
  mintavétel, műfaj és hallgatószám (most/csúcs), az egy állomáshoz tartozó
  csatornák pedig egy csoportban jelennek meg, így a minőségek egymás mellett
  összevethetők. A bitráta nélküli (Hi-Fi) csatorna gyakran FLAC; az
  ellenőrzés megmutatja, mi valójában. Az OASA betartja az oldal robots.txt
  fájlját: soha nem kéri le a `list.json`, `list.xml`, `tracklist.cgi`,
  `songsearch.cgi`, `/redirect/`, `/hls/`, `/js/` vagy a `main.cgi` és
  `play.m3u` kivételével bármely más útvonalat, és az ezekre mutató
  átirányítást is elutasítja. Az oldalra magára visszamutató stream-címet
  (lejátszási listából vagy közvetlen linkből) kihagyja, nem ellenőrzi. A
  teljes onlinestream.live-keresésre (oldal és lejátszási listák) 25
  másodperc jut, így a többi címtár találatainak ellenőrzésére is marad
  idő. A teljes eredményt 10 percig gyorsítótárazza; ha egyes lejátszási
  listák nem voltak olvashatók (időtúllépés, hálózati vagy szerverhiba,
  megszakított keresés), a keresés megmutatja, amit talált, egy ilyen
  megjegyzéssel: „onlinestream: 20 csatorna lejátszási listájából 3 nem volt
  olvasható; a lista hiányos lehet”, és a következő keresés újra az oldalhoz
  fordul. Az oldal beolvasása legfeljebb 2 MiB és 15 másodperc. Ha az oldal felépítése
  megváltozik, a keresés „a címtár formátuma nem ismerhető fel” jelzést ad,
  a többi címtár pedig továbbra is válaszol. A streameket mindig az eredeti
  forrásból játsszák le; semmi nem halad át az oldalon.

Minden jelöltből legfeljebb 256 KiB-ot, kb. 4 másodpercnyi adatot olvas, és
az ffprobe hálózati hozzáférés nélkül, csak a letöltött bájtokból állapítja
meg a kodeket, bitrátát, csatornaszámot és mintavételt. Élőnek számít a cím,
ha ICY fejlécet küld vagy nincs megadott hossza; a véges fájl (például
podcast) figyelmeztetést kap. Az oldal címével egyező nevű stream kerül
előre, így a több csatornát felsoroló műsorszolgáltatói oldalon a saját adó
áll az első helyen; egyébként egyenlő streamek közül a számcímeket küldő
kerül előbbre.

Az ellenőrzés ICY metaadatot kér, és ugyanabból a 256 KiB-ból kiolvassa az
első StreamTitle értéket, így minden találat jelzi, vannak-e számcímek: igen
(mintával), küldi, de üresek, csak az állomás neve vagy webcím, vagy nincsenek.
Az Ogg-megjegyzésekben (FLAC, Vorbis, Opus) és a HLS-ben (EXT-X-DATERANGE
címkék, illetve egy szegmens ID3-címkéi; ehhez egy médialistát és egy szegmens
első 32 KiB-ját olvassa) lévő címek is elérhetőnek számítanak: a címkapcsolat
ezeket is tárolja. A Latin-1 kódolású ICY-neveket és -címeket
helyesen jeleníti meg. A HLS mesterlistáknál a legjobb változat bitrátáját
(az `AVERAGE-BANDWIDTH` értéket már nem keveri össze a `BANDWIDTH` értékkel)
és az összes változatot mutatja. A FLAC a tárolójával jelenik meg („FLAC
Ogg-tárolóban, veszteségmentes”), és „bitráta ismeretlen”, ha a stream nem
közli.

A találatok csatornánként csoportosítva jelennek meg: azok a streamek,
amelyeknek neve (név híján a cím címkéje, például `phonk96` vagy `KissFM_HD`)
csak minőség-, bitráta- vagy kodekszavakban tér el, változataikkal egymás
mellett, mindegyik saját **Használat** és **Hozzáadás kiegészítő streamként**
gombbal láthatók; a **Használat** a csatorna nevét is kitölti, ha a stream
vagy a címtár megadja (címrészletet vagy gépnevet nem). A címtárak azonos nevű,
de különböző országbeli állomásai (például a németországi és az ukrajnai „Kiss
FM”) külön csoportba kerülnek, mindegyik a saját országával. Az http-n és
https-en vagy más porton elért azonos csatolási pont egyszer jelenik meg,
https előnyben; néhány működő http streamnél a kereső a https-t is kipróbálja
(ugyanazon a porton, majd a 443-ason) 16 KiB olvasással. Nem alapértelmezett
http-portról más https-portra csak akkor vált, ha a https-válasz ugyanazzal a
kodekkel, mintavétellel, csatornaszámmal és bitrátával szól, mert egy közös
szerver azon a porton másik állomást is futtathat. A „most szól” és
állomás-API-kat (JSON válaszok) ilyenként jelöli, a nem hang- vagy nem működő
címek külön, összecsukott listába kerülnek. Négynél több csatorna esetén
szűrőmező jelenik meg. Egy kérés weboldal átvizsgálásakor 32, címtárkeresésnél
16 címet ellenőriz; ha több volt, az eredmény jelzi, hány maradt, és a
**További N cím ellenőrzése** gomb a következő adagot ellenőrzi; kérés közben
a kereső gombjai le vannak tiltva, a korábbi adagok megjegyzései megmaradnak.
Ha már fut egy keresés, a kérés legfeljebb 30 másodpercig vár rá.

Biztonság: csak admin indíthatja, egyszerre egy keresés fut, és semmit nem
ment. A loopback, privát, link-local és egyéb nem nyilvános címeket
feloldás után és átirányításkor is elutasítja, így a kereső nem használható
belső szolgáltatások elérésére. Helyi hálózati adóhoz
`OASA_STREAM_FINDER_ALLOW_PRIVATE=true` engedélyezi ezeket; ezt csak
megbízható adminisztrátorok mellett kapcsolja be. A `OASA_STREAM_DIRECTORIES`
értéke a `radio-browser`, `rcast` és `onlinestream` közül egy vagy több,
vesszővel elválasztva, vagy `none` (alapértelmezés: mindhárom); `OASA_STREAM_FINDER=false` az egész funkciót
kikapcsolja. A régi SHOUTcast `ICY 200 OK` válaszokat is kezeli. Ha az űrlap
User-Agent mezője ki van töltve, az átvizsgálás ezt küldi az állomásoldalnak,
a lejátszóknak és szkripteknek és minden jelölt streamnek (lásd
[Egyedi User-Agent](#egyedi-user-agent)), a radio-browser.info, az rcast.net
és az onlinestream.live címtárnak azonban soha. Az
`OASA_ONLINESTREAM_USER_AGENT` csak az onlinestream.live-nak küldött
User-Agentet írja felül; üresen az általános webes adatgyűjtési User-Agent
(`OASA_SCRAPER_USER_AGENT`) érvényes, ha be van állítva, különben az
`oasa-stream-finder/1.0`. Egy onlinestream.live-állomás csatornái egy
csoportban, a címtár csatornasorrendjében jelennek meg, a címtárból vett
csatornacímkével, mintavételi frekvenciával és hallgatószámmal.

Korlátok: azokat a címeket, amelyeket az oldal később JavaScriptben állít
elő (például egy alkalmazáscsomagban lévő REST API alapcímből), nem látja;
ilyenkor a címtárak segíthetnek. A csatornák csoportosítása névalapú
közelítés, ezért tévesen összevonhat vagy szétválaszthat csatornákat; a
webhely saját csatornakatalógusát nem olvassa (kivéve az onlinestream.live-ot,
amely maga sorolja fel egy állomás csatornáit). Egyetlen StreamTitle-minta nem
mutatja meg, hogy a cím sosem változik. Egy címtárkeresés legfeljebb 20
onlinestream.live-csatornát olvas, és kérésenként 16 találatot ellenőriz, így
mindhárom címtárral akár egy percig is tarthat. Az onlinestream.live olvasója
a 2026 decemberi oldalfelépítéshez készült, és csak egy kis, mesterséges
mintaoldallal van tesztelve, így az oldal átalakítása kódmódosítást igényel.
Ezeket a viselkedéseket csak szimulált szervereken teszteltük, a mintául
szolgáló valódi állomásokon és címtárakon nem. A „működik” csak az
ellenőrzés pillanatára igaz; a címtárak adatai harmadik féltől származnak, és
a talált stream rögzítésének jogszerűségét az üzemeltetőnek kell megítélnie.
Érvénytelen fejlécet (például vezérlőkaraktert) küldő szerver jelöltje
hibásként jelenik meg.

### Kiegészítő streamek állomásonként

A különböző állomások mindig egyszerre, külön rögzítővel rögzítenek. Egy
állomás saját streamjei közül is rögzíthet többet párhuzamosan, például az
MP3 és AAC változatot vagy a fő és a tartalék szervert. Az állomás ablakában
minden forrásnak külön füle van, a **Forrás hozzáadása** újat hoz létre; a
stream-kereső találatai „Hozzáadás kiegészítő streamként” gombot kínálnak.
Minden forrásnak saját címe, formátuma, bitrátája, fájlhossza, megőrzése és
címbeállítása van. A mentés minden módosított fület elment; az elutasított
forrás az okkal együtt nyitva marad, a többi elmentődik.

A kiegészítő stream külön állomássorként tárolódik (`<azonosító>-<címke>`,
„Állomás (címke)” néven; a nem kötelező „Mappa neve” mező,
az API-ban `slug`, más, egyedi mappanevet választ betűkből, számjegyekből,
`-` és `_` jelekből), a fő állomáshoz kapcsolva, saját rögzítővel,
idővonallal, metaadatokkal, profillal, napi archívum-szabállyal és
megőrzéssel. A címke 1–40 betű (ékezetes is), számjegy, szóköz vagy
`. _ ( ) + / -` jel lehet, és betűvel vagy számjeggyel kezdődik; a mappanévbe
csak az ASCII betűi és számjegyei kerülnek, ezért az ilyen nélküli címkéhez,
valamint akkor, ha a mappanév már foglalt, külön mappanevet kell megadni.
Hozzáadáskor a fő állomás szegmenshosszát, megőrzését és
leírását veszi át. A fő állomás indítása vagy leállítása a kiegészítő
streameket is indítja vagy leállítja (a rögzítés közben hozzáadott stream
azonnal indul); minden stream külön is indítható és leállítható. Kiegészítő
streamnek nem lehet kiegészítő streamje. Az állomáslista a fő állomás alatt
mutatja őket. A különböző streamek felvételeit nem fűzzük össze és nem
hasonlítjuk össze; az egyik stream hézagát nem töltjük ki a másikból.

### Egyedi User-Agent

Egyes stream-szerverek elutasítják az ismeretlen klienseket, vagy csak ismert
lejátszókat szolgálnak ki. Az állomásűrlap „A stream-szervernek küldött
User-Agent” mezője egy állomáshoz vagy kiegészítő streamhez egyedi értéket
állít be. Üresen (ez minden meglévő állomás alapállapota) semmi nem változik:

- az FFmpeg-rögzítés és az ffprobe formátum-ellenőrzés az FFmpeg saját
  `Lavf/<verzió>` értékét küldi;
- az ICY számcím-kapcsolat `oasa-archiver/1.0`-t küld;
- a stream-kereső `oasa-stream-finder/1.0`-t küld.

Az egyedi értéket a rögzítés (az FFmpeg átirányításkor és HLS esetén a
lejátszási listánál és minden szegmenskérésnél is továbbadja), a
formátum-ellenőrzés, az ICY számcímek és a stream-kereső oldal- és
stream-ellenőrzése, valamint a műsorújság HLS ID3-olvasója használja. A
radio-browser.info, az rcast.net és az onlinestream.live címtár soha nem
kapja meg.

**User-Agent weboldalak olvasásához:** az `OASA_SCRAPER_USER_AGENT` beállítás
(nyomtatható ASCII, legfeljebb 256 bájt; mentéskor ellenőrizzük) megy minden
weboldal-olvasáskor: a stream-kereső lap-, keret-, szkript- és
lejátszásilista-olvasásainál, a műsorújság-oldalaknál és iCalendar/XMLTV
csatornáknál, valamint a radio-browser.info, az rcast.net és az
onlinestream.live címtárnál (a radio-browser beszédes alkalmazásnevet kér, pl.
`MyArchive/1.0 (+https://example.org)`). A legspecifikusabb érték nyer: a
stream-keresőnél az állomásűrlap User-Agentje (HLS ID3-olvasásnál az
állomásé), utána a műsorújság-forrás saját `user_agent` értéke (az
onlinestream.live-nál csak az `OASA_ONLINESTREAM_USER_AGENT`), majd ez a
beállítás, végül a beépített `oasa-stream-finder/1.0` vagy `oasa-epg/1.0`. Az
állomás stream-User-Agentje sosem megy a címtáraknak.

Szabályok: legfeljebb 256 nyomtatható ASCII-karakter, sortörés és más
vezérlőkarakter nélkül; a szélső szóközöket eltávolítjuk; üresen az
alapértelmezés érvényes. Az értéket az űrlap, az API, az `OASA_STATIONS`
esetén az indítás, és használat előtt újra ellenőrzi. A stream-címhez
hasonlóan a módosítás a rögzítés következő indításakor lép életbe; a futó
rögzítő az induláskori értéket használja.

Az új kiegészítő stream hozzáadáskor átveszi a fő állomás értékét; a fő
állomás későbbi módosítását nem örökli. Minden kiegészítő stream külön, a saját
Szerkesztés gombjával módosítható. Az értéket csak adminisztrátorok látják az
állomáslistában és az API-ban (a `GET /api/stations` más felhasználóknak
kihagyja), mert egyes szolgáltatók hozzáférési kulcsként működő User-Agentet
adnak ki; az érték nem kerül naplóba. A lista jelöli az egyedi értékű
állomásokat („Egyedi User-Agent”).

Az `OASA_STATIONS` opcionális `user_agent` mezője a többi mezőhöz hasonlóan
deklaratív: minden indításkor érvényesül, elhagyása pedig visszaállítja az
alapértelmezést, így egy deklarált állomásnál a webes felületen beállított
érték a következő indításkor felülíródik. Az ilyen állomásokat a lista és az
űrlap „Az OASA_STATIONS-ben megadva” jelzéssel mutatja.

Felelősség: böngészőnek vagy adott lejátszónak látszani sértheti a
szolgáltató felhasználási feltételeit. Az alapértelmezés őszinte marad; hogy
egy egyedi érték elfogadható-e, azt — a rögzítés jogszerűségéhez hasonlóan —
az üzemeltető dönti el. FFmpeg 9.1-gyel (MP3 HTTP-n, átirányítás és HLS) csak
helyi tesztszerverekkel kipróbálva; a `user_agent` opciót nem ismerő nagyon
régi FFmpeg-változatokkal a rögzítés hibával, várakozás után újrapróbálva
áll le, ami az állomáslistában hibaként látszik.

### Címek és csak címeket gyűjtő állomások

Az OASA egy állomás címeit a rögzítéstől külön, saját kapcsolaton olvassa. Ha
a szerver küld `icy-metaint` fejlécet, ICY metaadatot használ; ha nem, az
adásba ágyazott címeket olvassa:

- MP3/ADTS adásba illesztett ID3v2 címkék (Triton vagy iHeart módra): TIT2,
  TPE1, TALB, TXXX, WXXX, COMM és a nyomtatható Triton `com.*` PRIV szöveg. A
  kereső szigorúan ellenőrzi a fejlécet („ID3”, 3-as vagy 4-es verzió,
  syncsafe méretbájtok, címkénként legfeljebb 256 KiB), egyszerre legfeljebb
  egy címkét tart, és fuzz-teszttel ellenőrzött.
- Láncolt Ogg Vorbis, Opus és FLAC adások Vorbis-megjegyzései (`TITLE`,
  `ARTIST`); minden új lánc új cím.
- HLS szegmensek időzített ID3 címkéi (minden szegmensnek csak az eleje
  töltődik le) és az `X-TITLE`/`X-ARTIST` mezős `EXT-X-DATERANGE` sorok. Az
  állomás küldheti a címkét csak címváltáskor is: a kapcsolat megmarad, ha
  már érkezett címke, vagy ha az MPEG-TS szegmensek időzített ID3-adatfolyamot
  jeleznek; egyébként öt címke nélküli szegmens után véget ér.

A címkapcsolat a stream-kereső címszabályait követi: a stream címének, minden
átirányításnak és minden HLS-változat- vagy szegmenscímnek nyilvános címre
kell feloldódnia (az ellenőrzés minden kapcsolat feloldott címén fut, így a
befelé mutató DNS-válasz is elutasított), különben a címek állapota
"metadata address is not on the public internet". Helyi hálózati állomás
címei csak `OASA_STREAM_FINDER_ALLOW_PRIVATE=true` mellett érkeznek; magát a
rögzítést ez nem érinti.

Az `OASA_TITLE_TRACKING=false` (alapértelmezés `true`) a rögzített streamekhez
nem nyit címkapcsolatot, ami megtakarítja annak adatforgalmát: ezekhez az
állomásokhoz ilyenkor nem érkeznek címek. A csak címeket gyűjtő állomásokra nincs
hatása.

Az állomáslista mutatja, honnan jönnek a címek („címek ICY-ból”, „címek az
adásba ágyazott címkékből (a hang eldobva)”). Rögzítő állomásnál az olyan
adást, amelyben egyáltalán nincs címcímke, 15 percenként feladja, hogy ne
töltse le kétszer feleslegesen.

**Változási szabályok.** A változások általában a megfigyelés idejével
tárolódnak. HLS esetén az érvényes `EXT-X-DATERANGE` kezdőidő vagy a szegmens
`EXT-X-PROGRAM-DATE-TIME` ideje szolgál időbélyegként, ha rendelkezésre áll.
Az egymás után ismétlődő cím
nem tárolódik újra, újrakapcsolódás vagy újraindítás után sem, amíg még
szól; az új kapcsolat ilyenkor átviszi, így a mostani cím ismert marad. Az
A→B→A váltás 3 másodpercen belül tárolódik, de villogásként jelölve, és a
listák összevonják; ha B ezután visszatér és megmarad, bekerül a listába. Az
üres vagy csak írásjelekből álló cím (reklám,
állomásazonosító) kifejezett „nincs cím” bejegyzés, amely lezárja az előző
számot; exportban sosem üres sor. Ugyanaz a dal 5 másodpercen belül más
kis- és nagybetűkkel vagy fordított sorrendben egyszer marad meg, a rendes
írásmódú változat előnyével; a kis- és nagybetű, az írásjelek, valamint az „&”
és az „and” közti különbség nem számít („PANIC AT THE DISCO - HIGH HOPES” és
„High Hopes - Panic! At The Disco” ugyanaz a dal). A kapcsolódáskori pufferben érkező címek már
lejátszott hanghoz tartoznak: `icy-br` fejléc esetén a kezdeti médiaóra
beállásáig várnak, majd a hangbeli pozíciójuk idejét kapják. Ha a kapcsolat
előbb megszakad, a becslés `late` jelölésű; bitráta nélkül a kezdeti címek
érkezési ideje marad meg `late` jelöléssel. A szöveg UTF-8 marad, ha
érvényes, egyébként Windows-1252, majd Latin-1 szerint olvasódik, így az
ékezetek sosem válnak „�”-vé. Az egybájtos ID3-szöveg is e szabály szerint
olvasódik, bármilyen kódolást jelez a címke. A szerver által az utolsó
karakter közepén levágott UTF-8 cím csak azt az egy karaktert veszíti el, ha
egy másik ékezetes betű vagy az ID3-címke megadott kódolása mutatja, hogy
UTF-8. A NUL-kitöltés és a vezérlőkarakterek
eltűnnek, a sortörések szóközzé válnak, és egy cím legfeljebb 1000 bájt. A
nyers szöveg tárolódik, az előadó és a cím pedig a „ - ” mentén válik szét,
ha ez egyértelmű. Az ICY `StreamUrl` és az ID3 `WXXX` érték tárolódik, de
sosem töltődik le. A bontások és hibák állomásonként legfeljebb percenként
egyszer kerülnek a naplóba, címek nélkül.

**Állomásbeállítások** (az állomás ablaka; zárójelben az `OASA_STATIONS`
kulcsa):

- Mit mentsen (`capture`): hangot és címeket (`audio`, alapértelmezés) vagy a
  „Csak dalcímek” formátummal hangot nem (`metadata`).
- Címek szövegfájlja (`metadata_log`): „Időbélyegekkel” (`timestamps`,
  alapértelmezés) vagy „Csak műsorlista” (`tracklist`).
- Előadó és cím sorrendje (`title_order`): `artist-title` (alapértelmezés),
  `title-artist` vagy `auto`. Az `auto` a váltakozó forrásokhoz való, például
  ha csupa nagybetűs „ELŐADÓ - CÍM” után „Cím - Előadó” jön: a nagybetűs
  változat előadóval kezdődőnek számít, és a rendes írásmódú marad meg. Az
  ilyen párból megállapított sorrend érvényes a nagybetűs változat nélkül
  érkező címekre is, újraindítás után is; az első pár megérkezéséig (új,
  dal közben kapcsolódó állomásnál) a címek előadó-cím sorrendűnek számítanak.
- Kizárólista (`title_ignore`): legfeljebb 20 reguláris kifejezés (RE2,
  kis- és nagybetűtől függetlenül, egyenként legfeljebb 200 karakter)
  szlogenekhez és állomásazonosítókhoz, például `^www\.` vagy `Hudba na
  maximum`. Az illeszkedő címek `ignored` jelöléssel tárolódnak, de
  kimaradnak a műsorlistákból, a szövegfájlból és a napi jegyzetekből.

**Csak címek.** A csak címeket gyűjtő állomás indítása csak a címolvasót
indítja. Nem fut FFmpeg-rögzítés, és nem készül szegmens vagy szegmenssor. Az
adás továbbra is érkezik, mert a címek benne utaznak, de a hang érkezéskor
eldobódik, és sosem kerül lemezre; HLS esetén csak a lejátszási listák és a
szegmensek eleje töltődik le. A címek az adatbázisba és állomásonként és
UTC-naponként egy szövegfájlba kerülnek:
`<OASA_STORAGE>/recordings/<slug>/metadata/ÉÉÉÉ-HH-NN.txt`. A fájl fejléce
megnevezi az állomást és az adást (felhasználónév, jelszó és lekérdezés
nélkül), és jelzi, hogy az idők UTC-ben vannak:

```
# OASA title log: Example Radio
# Stream: https://radio.example/live
# Times are UTC (RFC 3339). Format: with timestamps
2026-12-10T08:15:03Z	Artist - Title
2026-12-10T08:18:00Z	-
```

Egy sor `idő<TAB>szöveg`, cím nélküli időnél `-` (kivéve, ha az állomás még
sosem küldött címet). A szöveg a tárolt előadóból és címből képzett
`Előadó - Cím`, ha a cím szétválasztható volt, így a sorrend-beállítás
érvényesül; egyébként a nyers szöveg. A letöltések ugyanígy készülnek. Az a
sor, amelyet ugyanannak a dalnak egy másik változata még lecserélhet
(nagybetűs változat, vagy `auto` esetén bármely cím), valamint a műsorlista
minden sora kb. 6 másodperccel később íródik ki, így a fájl mindig megegyezik
az adatbázisból készített
letöltéssel. A műsorlista formátum
soronként egy `Előadó - Cím` sort ír, üres bejegyzés, villogás és egymás
utáni ismétlés nélkül (a 3 másodpercnél rövidebb szünet után visszatérő cím
ugyanaz a lejátszás). Az éjfél után létrejövő fájl `# Playing at …`
megjegyzéssel kezdődik a még szóló címről, ami folytatja, nem ismétli azt.
Állomásonként egy író fűzi hozzá a sorokat, soronként egyetlen írással egy
nyitva tartott, éjfélkor (UTC) váltott `O_APPEND` fájlba; a sorok 10
másodpercen belül és leállításkor fsync-et kapnak, az új fájl
könyvtárbejegyzésével együtt. Összeomlás után a
megszakadt utolsó sort sortörés zárja le; a fájlok sosem rövidülnek. Az
adatbázishiba sosem veszíti el a szöveges sort (a sor újra próbálkozik), és a
címkapcsolat akkor is fut, ha az adatbázis nem írható. A megtelt lemez sosem
akasztja meg az adatbázist (percenként egyszer naplózódik); sikertelen írás
után a fájl újra megnyílik, és a megszakadt sort sortörés zárja le. A forrás
által törölt cím (üres ICY `StreamTitle`, üres ID3-címkeret, üres `X-TITLE`
értékű HLS `EXT-X-DATERANGE`, `TITLE`/`ARTIST` nélküli új Ogg-lánc) lezárja
az előző számot; a csonka Ogg-megjegyzésblokk (nagy borítókép) nem. Az első
HLS-lejátszási listában már szereplő címek közül csak a kapcsolódáskor szóló
tárolódik. A „DJ Bobo - Freedom”-hoz hasonló, `ARTIST` nélküli Ogg- és ID3
`TITLE` értékek az ICY-címekhez hasonlóan válnak szét. A címet hordozni nem
képes adást a program a harmadik egymást követő ilyen válasz után 10
percenként próbálja újra (egyetlen tartalék- vagy karbantartási oldal után a
szokásos várakozás jár).

A csak címeket gyűjtő állomás állapota `tracking`, a listában „Csak a
dalcímeket gyűjti” felirat jelzi, és az indítás/leállítás, az automatikus indítás, a
Telegram `/start_recording` és `/stop_recording`, a kapacitáskorlátok és az
`OASA_STATIONS` ugyanúgy működik, mint rögzítő állomásnál. A sávszélessége
(mért) beleszámít az `OASA_MAX_INPUT_KBPS` korlátba; FFmpeg-folyamat nincs,
ezért CPU-értéke sincs. Az állapot- és haladásfigyelés a címkapcsolatot
jelenti, nem azt, hogy „nincs új szegmens”. Az üzemmódok közti váltás a
következő indításkor lép életbe.

**Letöltés.** A `GET /api/stations/{id}/metadata-log?date=ÉÉÉÉ-HH-NN` egy
UTC-napot az adatbázisból állít elő `text/plain; charset=utf-8` típussal,
`<slug>-ÉÉÉÉ-HH-NN-<formátum>.txt` mellékletként. A `format=tracklist|timestamps`
választja a formátumot (alapértelmezés: az állomás beállítása), a `bom=1`
UTF-8 bájtsorrend-jelet tesz elé a Windows Jegyzettömbhöz. Minden
bejelentkezett felhasználó használhatja, rögzítő állomásokra is. Az Archívum
rész a választott naphoz mindkét formátumot linkeli, a Telegramon pedig
`/metalog ID DÁTUM [tracklist|timestamps]` van. A műsorlista-export
(`/api/timeshift/tracks/export`) `format=json` értéket, valamint `date`
mellett `format=tracklist|timestamps` értéket (ugyanazt a címnaplót) is
elfogad; a fájlnév `<slug>-<ÉÉÉÉ-HH-NN vagy all>-tracks.<kiterjesztés>`, és a
`bom=1` itt is működik. Minden
export és az idővonal megadja a címek végét a következő változásból, de sosem
az igazolt metaadat-lefedettségen túl.

A csak címeket gyűjtő állomás napi archívumszabálya a nap címfájlját
(időbélyegekkel) archiválja a nap egyetlen fájljaként, és a szabály
beállításai és jogi megerősítése szerint tölti fel; az Archive.org elem
médiatípusa ilyenkor is „audio”, hangot pedig sosem tölt fel. A megőrzés a
megőrzési időnél régebbi napok címfájljait csak engedélyezett megőrzésű
állomásoknál és csak `OASA_RETENTION_DELETE` mellett törli; az adatbázisban
lévő címek megmaradnak.

Korlátok: a löket időzítése az `icy-br` szerinti állandó bitrátából és a
címkapcsolatból becsül; ez eltérhet a rögzítő kapcsolatától. Az Ogg- és az
adásba ágyazott ID3-címek a kapcsolódáskor `late` jelölést kapnak. A HLS
10 percnél régebbi vagy jövőbeli időpontokat nem használ; használható dátum
hiányában az időpont becslés. Ha egy dal két változata összevonódik,
az adatbázis frissül, de a szövegfájlba már kiírt sor marad.

### Figyelt Icecast- és SHOUTcast-szerverek

A „Figyelt szerverek” rész más üzemeltetők Icecast- és SHOUTcast-szervereit
figyeli a **nyilvános** állapotoldalaik alapján: milyen csatolási pontok
(mountok) vannak, hány hallgatójuk van, és mi szól rajtuk. Sosem olvas
`/admin/` oldalt, sosem küld hitelesítő adatot, és sosem nyitja meg a hangot.

Az adminisztrátorok a szerver címével adnak hozzá szervert (maga a szerver,
egy rajta lévő stream vagy egy állapotoldal; egy stream címéből, például
`/live.mp3` vagy `/stream/1/`, a szerver gyökércíme lesz, egy állapotoldal
vagy egy `/` végű cím viszont megtartja a könyvtárát, ha a szerver egy proxy
útvonala mögött van), megadhatnak címkét, lekérdezési időközt (alapértelmezés 30 másodperc,
legalább 10) és User-Agentet; a bejelentkezett felhasználók mindent láthatnak.
Az állapotoldal fajtáját az első lekérdezés deríti ki, ebben a sorrendben
(az a fajta nyer, amelynek oldala csatolási pontokat sorol fel, az üres
oldalú előtt):

- Icecast 2.4+ `status-json.xsl`; a régebbi Icecast által üres mezőkre írt
  hibás JSON-t (és a címekben escape nélküli idézőjeleket) kijavítja, és egy
  forrást és forráslistát is olvas;
- SHOUTcast v2 `/statistics?json=1`, majd `/stats?sid=1&json=1`; egy
  `…/stats?sid=N` cím közvetlenül az N. streamet figyeli. Az a beállított
  stream, amelyhez nem csatlakozik forrás (`streamstatus` 0, és tartalék forrás
  sincs), nincs adásban: nem kerül a listára, a korábban látott csatolási pont
  pedig nem elérhető lesz;
- régebbi Icecast `status.xsl` (a HTML-táblázat, csak a „Mount Point”
  fejlécek és a „Címke:” cellák alapján);
- SHOUTcast v1 `/7.html`;
- Centova Cast, csak ha a cím a nyilvános
  `rpc.php?m=streaminfo.get&username=…`. Az általa jelzett, helyi vagy
  magánhálózati gépre mutató hallgatási címet elveti (kivéve, ha maga a panel
  is ilyen gépen van).

A fajtát újra megállapítja a „Lekérdezés most” után, a szerver mentése után
és három egymást követő hiba után (a szervert közben frissíthették).

Csatolási pontonként megőrzi a hallgatási címet, a nevet, a leírást, a
műfajt, a kodeket és a tartalomtípust, a bitrátát, a mintavételi
frekvenciát, a csatornák számát, a hallgatókat, a csúcsot, az aktuális címet,
a stream indulását és az állomás webcímét, valamint az első és utolsó
észlelés idejét. A nem érvényes UTF-8 cím (a SHOUTcast v1 a forrás által
küldött bájtokat ismétli) a streamek címeihez hasonlóan Windows-1252, majd
Latin-1 szerint olvasódik. A lekérdezés feltételes kéréseket használ (ETag,
Last-Modified), ha a szerver támogatja; hiba után minden alkalommal
megduplázza a várakozást, legfeljebb 30 percig (de sosem vár kevesebbet
magánál az időköznél); az állapotoldalt 2 MiB-ban
korlátozza, és a stream-cím kereső időkorlátait és címszabályait használja:
csak nyilvános cím, minden átirányítás újra ellenőrizve, hacsak az
`OASA_STREAM_FINDER_ALLOW_PRIVATE` nincs bekapcsolva. A User-Agent a szerver
sajátja, ha nincs, a webes adatgyűjtés globális User-Agentje, végül
`oasa-observer/1.0`. A SHOUTcast v1 a `/7.html` oldalt csak olyan kliensnek
küldi el, amelynek User-Agentje tartalmazza a „Mozilla” szót, a többinek
hangot küld, ezért ha nincs megadott User-Agent, az OASA ezt az oldalt
`Mozilla/5.0 (compatible; oasa-observer/1.0)` néven olvassa. Az Ön által
megadott User-Agentet változatlanul küldi; ha minden cím hanggal válaszol, az
OASA azonnal leáll, és azt jelzi, hogy „A cím hangot adott vissza, nem
állapotoldalt”; ilyenkor segíthet egy böngészőszerű User-Agent az adott
szerverhez.

Előzmények: lekérdezésenként egy hallgatói minta marad meg 48 óráig, utána
óránként a maximum és az átlag. Az `OASA_OBSERVER_RETENTION_DAYS` (alapból 90)
napnál régebbi mintákat és címeket törli, és azokat a csatolási pontokat is,
amelyek ennyi ideje nem elérhetők, és nincs hozzájuk kapcsolt állomás. A
táblázat 48 órás hallgatói kisgrafikont (beágyazott SVG, félórás maximumok,
legfeljebb percenként frissítve) mutat; csatolási
pontonként CSV vagy JSON export kérhető (hallgatók vagy címek).

Csatolási pontokból állomás:

- **Hozzáadás állomásként**: kitölti az állomás űrlapját a csatolási pont
  címével, nevével és leírásával; mentés után az állomás a csatolási ponthoz
  kapcsolódik.
- **Hozzáadás kiegészítő streamként**: a mellette kiválasztott fő állomáshoz
  adja és kapcsolja.
- **Címek kapcsolása**: meglévő állomást kapcsol hozzá.

A kapcsolt állomás műsorváltozásai közé bekerülnek a csatolási pont
címváltásai, `icecast-status` forrással és az állomás címszabályaival
(előadó/cím sorrend, kizárási lista, üres címek). Pontosságuk a lekérdezési
időköz. Amíg az állomás saját streamkapcsolattal fut (rögzít, vagy a streamből
gyűjti a címeket), a stream címei maradnak, az állapotoldal címei nem
tárolódnak hozzá.

A **Csak a címek gyűjtése** csak metaadatos állomást hoz létre („metadata”
rögzítési mód, azonnal és az OASA minden indulásakor elindul) a csatolási pont
hallgatási címével, „status” címforrással kapcsolva. Azonosítója a csatolási
pont nevéből készül, számmal kiegészítve, ha már más állomásé. Sosem nyitja
meg a hangot:
a címei az állapotoldalról jönnek, és a szöveges címnaplóba is bekerülnek. Ha
az állapotoldalon nincs cím (a csatolási pontnak nincs, hiányzik az oldalról,
vagy az oldal nem olvasható), a streamből olvassa a címeket, a hangot érkezéskor
eldobva, amíg az állapotoldalon újra van cím. Kikapcsolt `OASA_OBSERVER`
mellett, vagy amíg a csatolási pont szervere le van tiltva, az ilyen állomás
indulásától a streamet olvassa, és ugyanígy az is, amelyik akkor indul, amikor
az állapotoldalon nincs cím, vagy a szerver legutóbbi lekérdezése sikertelen
volt. A futó állomás néhány másodpercen belül a streamre vált, ha a szerverét
letiltják vagy eltávolítják (az `/unobserve` paranccsal vagy a konfiguráció
importálásával is), a csatolási pont kapcsolatát megszüntetik, vagy a címforrás
„stream” lesz. Sikertelen lekérdezés után az első sikeres, címet tartalmazó
lekérdezés visszaállítja az állapotoldali címeket akkor is, ha a cím nem
változott, vagy a szerver HTTP 304 választ ad; a változatlan címből nem
keletkezik új címváltás. A helyreállás a következő lekérdezéskor észlelhető,
beleértve a hibák utáni várakozási időt is. Valódi Icecast-szervereken még
nem volt kipróbálva.

A stream-cím kereső az Icecast vagy SHOUTcast által kiszolgált jelöltnél
felajánlja **A szerver összes csatolási pontjának megjelenítése** lehetőséget:
egyszer elolvassa az állapotoldalt (semmit sem ment), és a csatolási pontokat
csatornanév szerint csoportosítja, a bitráta-változatokat egymás mellett, ami
a többcsatornás és többféle bitrátájú állomásoknál segít. „A szerver
figyelése” felveszi a szervert.

Telegram: `/servers`, `/server ID [OLDAL]` (csatolási pontok címmel és
hallgatókkal, lapozógombokkal), `/mount ID`; adminoknak `/observe URL` és
`/unobserve ID`. A bot csak eltárolja a szervert; az első lekérdezés
másodperceken belül következik.

Beállítások: `OASA_OBSERVER` (alapból igaz; kikapcsolva a szerverek
megmaradnak, de nincs lekérdezés), `OASA_OBSERVER_RETENTION_DAYS` (1–3650), és
konténerekhez az `OASA_SERVERS`, egy JSON-lista, amely az `OASA_STATIONS`-höz
hasonlóan minden indításkor érvényesül:

```json
[{"base_url": "https://radio.example:8000/", "label": "Example", "interval": 30,
  "enabled": true, "user_agent": ""}]
```

A megadott szerverek jelölve vannak a listában, és ott nem távolíthatók el; ha
egyet kivesz az `OASA_SERVERS`-ből, a következő indításkor közönséges szerver
lesz.

Korlátok: az elemzőket minden formátumot utánzó, mesterséges állapotoldalakon
teszteltük, valódi szervereken nem; az állapotoldalak verziónként és
tárhelypanelenként eltérnek, ezért egy szerver kézi ellenőrzést igényelhet.
Egyes magyar szolgáltatók `api/info.cgi` formája nem támogatott. A
hallgatószám az, amit a szerver jelent.

### Formátumválasztás

Minden indításkor és újracsatlakozáskor az ffprobe külön kapcsolaton
megvizsgálja a forrást (kodek, bitráta, csatornaszám, mintavétel), az
eredményt és a választott kódolást az állomáslista „…” menüje és az
`/api/stations` `source` mezője mutatja. Élő adásnál a bitráta gyakran
nem ismert; ilyenkor a döntés óvatos (másolás, illetve alapértelmezett
Opus-bitráta).
Az új állomás űrlapja `OASA_DEFAULT_SEGMENT_MINUTES` perces szegmensekkel
(alapértelmezés 30, 1–60) és `OASA_DEFAULT_RETENTION_DAYS` napos megőrzéssel
(alapértelmezés 30, 1–3650) indul. A meglévő, az `OASA_STATIONS`-ben megadott és
az API-val létrehozott állomásokat ez nem érinti.

Az új állomás változatlanul másolja a streamet (az állomás ablakában a „Felvételek
mentési formátuma: Eredeti”, ugyanaz, mint a `copy` profil). Az „Automatikus” a
lenti táblázat többi profilját kínálja. Az Opus, az MP3 és az AAC bármilyen
beírt bitrátát elfogad, a FLAC veszteséges streamnél 16 bites. Ezeknél a
formátumoknál forrásonként ez is beállítható:

| Beállítás (az API-ban `sound`) | Értékek |
| --- | --- |
| Bitráta | Opus 16–512 kbit/s (monóban legfeljebb 256), MP3 32–320 (32 kHz alatt legfeljebb 160), AAC 16–512 |
| A bitráta típusa (`rate_mode`) | `vbr`: a hanghoz igazodik, átlagban teljesül; `cbr`: mindig azonos; üresen a kódoló sajátja (Opus `vbr`, MP3 `cbr`). AAC-nál és FLAC-nál nincs |
| Csatornák (`channels`) | `mono`, `stereo` vagy üres: ahogy érkezik |
| Mintavétel (`sample_rate`) | 22050, 24000, 32000, 44100, 48000 vagy 0: ahogy érkezik. Az Opus mindig 48 kHz |
| A kiszolgáló terhelése (`effort`) | `low`: kíméli a processzort, `high`: kissé jobb vagy kisebb; üresen automatikus. AAC-nál nincs |

Az állandó bitrátájú MP3 kötött fokozatú, ezért a 100 kbit/s helyett 96 lesz; az
ablak ezt jelzi, és megmutatja a várható tárhelyigényt. A módosítás a felvétel
következő indításától érvényes. A **Mentés és azonnali használat**
(`POST /api/stations/{id}/restart`) újraindítja a módosított forrásokat; ilyenkor
néhány másodperc hang kimarad, és az éppen készülő fájl ott véget ér.

| Profil | Mit csinál | Veszteség | Mikor ajánlott |
| --- | --- | --- | --- |
| `copy` (alapértelmezett) | Csak másol (FLAC: veszteségmentes újrakódolás, lásd lent); nem másolható kodeknél hibát jelez és újrapróbál | nincs | pontosan azt archiválja, amit az adó küld |
| `efficient` | Az MP3 forrást valós időben Opusra kódolja kb. az MP3 bitrátájának felén (sztereó 48–128, mono 24–64 kbit/s; ismeretlennél 96/48; pl. MP3 128k → Opus 64k); az AAC, Opus és Vorbis forrást másolja; a FLAC-ot Opus 128/64 kbit/s-ra, a többi nem másolható kodeket az `auto` szerint kódolja | MP3 és FLAC forrásnál van, visszafordíthatatlan | sok MP3 adó, kb. fele tárhely |
| `lossless` | A másolható kodeket másolja; a nem másolható forrást (pl. PCM, AC-3, MP2) Opus helyett FLAC-ba kódolja | a forrás saját veszteségén túl nincs | a dekóder minden bitjének megőrzése |
| `auto` | Másolja a forrást; ha a kodek nem másolható (pl. MP2, AC-3, PCM), Opusra kódol a forrás bitrátájához igazítva (sztereó 32–128, mono 24–64 kbit/s, ismeretlennél 96/48), 2-nél több csatornát sztereóra kever | másolásnál nincs | általános archiválás |
| `auto-compact` | Mint az `auto`, de 160 kbit/s feletti sztereó, 96 kbit/s feletti mono vagy FLAC forrást Opus 128/64 kbit/s-ra kódol | átkódoláskor kicsi, de visszafordíthatatlan | sok állomás, kevés tárhely |
| `music-64/96/128` | Opus zene a megadott bitrátán, de soha nem a forrás ismert bitrátája fölött | van | méretre optimalizált zene |
| `speech-mono-24/32` | Opus mono beszéd | van | beszédrádió, podcast |
| `legacy` | a régi mód/kodek/bitráta beállítás változatlanul | átkódolásnál van | meglévő állomások |

A részletek MP3 (alapértelmezés 192 kbit/s), Opus (alapértelmezés 96 kbit/s),
FLAC (veszteségmentes, 8-as tömörítési szint) vagy újrakódolás nélkül az
eredeti formátumban exportálhatók; lásd
[részletformátumok és eredeti szegmensek](#részletformátumok-és-eredeti-szegmensek). A veszteségmentes felvételből
készült FLAC részlet bitpontos kivágás; veszteséges felvételnél a dekódolt hang
veszteségmentes másolata, nagyobb, de további generációs veszteség nélkül.

Másolható kodekek és tárolók: MP3 (`.mp3`), AAC/HE-AAC (ADTS `.aac`),
Opus (`.opus`), Vorbis (`.ogg`), FLAC (`.flac`).

**Veszteségmentesség.** A másolás nem kódol újra: a hangkeretek bitre
azonosak azzal, amit az adó küld; csak a tároló és a szegmenshatárok (keret
határán) változnak, ezért a fájl nem bitazonos a teljes adásfolyammal. Az
internetes rádiók szinte mind veszteséges (MP3, AAC, Opus) adást
sugároznak; ennél jobb minőség nem nyerhető vissza, és veszteséges forrást
FLAC-ba menteni csak a méretet növeli. Valódi veszteségmentes archívum csak
FLAC forrás másolásával készül. Minden átkódolás újabb, visszafordíthatatlan
veszteség; az Opus a forrásnál alacsonyabb bitrátán is gyakran hasonló
minőséget ad, de ez műsorfüggő, és itt nem hallásvizsgálattal igazolt.
A transzkódolás CPU-t igényel; a másolás gyakorlatilag nem. Az `efficient`
profil feleződő bitrátája azt az általános tapasztalatot követi, hogy az
Opus kb. fele bitrátán éri el az MP3 minőségét; már veszteséges jelet kódol
újra, így marad generációs veszteség, és hallásvizsgálattal nem igazoltuk.

**Kódolási erőfeszítés.** Az Opus `-vbr on -application audio` beállítással
és tömörítési szinttel (0–10), a FLAC tömörítési szinttel (0–12) készül. A
magasabb szint több CPU-időért ugyanazon a bitrátán jobb minőséget (Opus)
vagy kisebb fájlt (FLAC) ad; a kodeket és a bitrátát sosem változtatja. Az
`OASA_ENCODER_EFFORT=auto` (alapértelmezés) mellett a worker induláskor
megméri, milyen gyorsan kódol egy mag Opust 10-es szinten (20 másodperces
szintetikus minta, naplózva), és felvétel indításakor azt a legmagasabb
szintet választja, amelynél az összes futó rögzítő legfeljebb a CPU-magok
negyedét használná; a FLAC ennek megfelelően 8-as, 5-ös vagy 2-es szintet
kap. Az `OASA_ENCODER_EFFORT=0`…`10` rögzíti az Opus szintet (a FLAC
legfeljebb 8). A választott szint az állomás „Forrás” sorában látszik, pl.
`opus 64k (efficient re-encode of mp3 128k), level 10`. A becslés modell, nem
a futó rögzítők mérése; az FFmpeg saját demuxolását és más terhelést nem
tartalmazza.

**FLAC szegmensek.** Az FFmpeg nem ír megbízható hosszt a FLAC szegmensekbe
(semmit, illetve az utolsó szegmensnél a teljes futás hosszát), ezért az
indexelő a FLAC szegmensek hosszát a dekódolt minták számából,
az ADTS AAC és az Ogg (Opus, Vorbis) hosszát a hangcsomagok hosszából
méri. Az Icecast minden címváltáskor új Ogg-láncot kezd, és az újabb
FFmpeg-verziók a lánchatárt a szegmensbe is átmásolják; ilyenkor a fájl
fejléce csak az utolsó lánc hosszát adja meg. Így a régebbi ffprobe
hiányzó vagy pontatlan FLAC-csomagidőzítése is kezelhető. Ezeknél
a formátumoknál a mért hossz elsőbbséget élvez a szegmenslistával
szemben: a fesztávjánál kevesebb hangot tartalmazó fájl nem nyúlik rá
a teljes fesztávra, a futás első szegmensét pedig – amelyet az FFmpeg
akkor is 0-tól listáz, ha az első csomagja később kezdődik (láncolt
Ogg-folyam közepére csatlakozva) – a fesztávja végéhez igazítja.

**A FLAC szegmensek önálló fájlként íródnak újra.** A teljes futást egy
FFmpeg-kódoló végzi, ezért az általa lezárt szegmensek nem független fájlok:
a STREAMINFO-ban a total_samples 0 és nincs MD5 (a futás utolsó szegmensében
pedig a teljes futás mintaszáma és MD5-je áll), a keretszámok pedig fájlról
fájlra folytatódnak, így az ffprobe perces vagy órás kezdőidőt és hossz
nélküli fájlt mutatott, a lejátszók rossz hosszt jeleztek, a `flac -t` pedig
az utolsó fájlnál MD5-eltérést. Egy kész FLAC szegmens indexelésekor (a
leállított futás utolsó, a mentés által indexelt szegmensénél is) a rögzítő
először ugyanazon a FLAC-szinten újra dekódolja és kódolja egy ideiglenes
fájlba (veszteségmentesen; a keretszámok 0-tól indulnak, és a kódoló a
szegmens saját total_samples és MD5 értékét írja), ffprobe-bal ellenőrzi
(van hossza, 0-nál kezdődik, ugyanannyi hangot tartalmaz), telepített
referencia `flac` eszköz esetén `flac -t`-vel is, és csak ezután nevezi át az
eredeti helyére. Az index, a feltöltési ujjlenyomat és a címkék ezután
számolódnak. Ha az újraírás nem sikerül, az eredeti marad, és a korábbi módon
indexelődik, naplósorral. Az index által már ismert fájl sosem íródik újra,
így a feltöltött és ellenőrzött fájlok ellenőrzőösszege változatlan; az e
verzió előtt rögzített szegmensek megtartják az FFmpeg fejléceit (hosszukat
továbbra is a dekódolt mintákból méri).

**A FLAC forrásokat veszteségmentesen újrakódolja, nem másolja.** A FLAC
rádiók láncolt Ogg FLAC-ként sugároznak: minden számváltáskor új lánc indul,
saját fejlécekkel és 0-tól induló keretszámokkal. A FLAC keretek magukban
hordozzák a keretszámukat, ezért a `.flac` fájlba másolt keretek időbélyegei
minden lánchatáron újraindulnak; a fájlban nincs teljes mintaszám, és a
lejátszók, a tekerés, az indexelés és a mentés is hibázik rajta (élő teszt: 25
fájlból 13-ban visszafelé lépő időbélyegek, 344 sikertelen indexelési
kísérlet, egy 1225 másodperces időszakból 556 s használható). Ezért minden
profil, amely egy FLAC forrást másolna (`copy`, `auto`, `lossless`),
dekódolja és a mindenkori FLAC-szinten újra FLAC-ba kódolja. Egy valódi,
láncolt Ogg FLAC folyam 349 másodperces felvételén mérve (3 lánc, 44,1 kHz
sztereó, kb. 1,1 Mbit/s; FFmpeg 9.1, Ryzen 7 6800H), a rögzítő
szegmensbeállításaival:

| Változat | CPU-idő | Időbélyegek | Dekódolt minták | Méret |
| --- | --- | --- | --- | --- |
| másolás `.flac`-ba (korábban) | 0,37 s | a lánchatárokat tartalmazó szegmensben 4 visszaugrás, 695 dekóderhiba | azonosak | 46,46 MB |
| másolás Ogg-ba (`.oga`) | 0,35 s | folytonosak, de a lánchatárt tartalmazó szegmensnek nincs hossza, és új folyamfejlécek vannak benne | azonosak | 46,64 MB |
| FLAC újrakódolás, 5-ös szint | 1,43 s | folytonosak | azonosak | 46,45 MB |
| FLAC újrakódolás, 8-as szint | 1,46 s | folytonosak | azonosak | 45,42 MB |

Az „azonosak” azt jelenti, hogy az összes szegmens dekódolt PCM-jének MD5-je
megegyezik a forrásfolyaméval, amelyet az FFmpeg és a referencia `flac`
dekóder is dekódolt. Az újrakódolás egy CPU-mag kb. 0,4%-ába kerül, folytonos
keretszámokat ír, és a hangot bitre pontosan megtartja, ezért ezt választottuk.
A FLAC fájlok nem bájtra azonosak a sugárzott keretekkel (a kódoló döntései és
a keretszámozás eltérnek), és a forrás Ogg-megjegyzései (címek) nem maradnak
meg. Az állomás „Forrás” sora ezt mutatja: `flac (lossless re-encode of flac
for continuous timestamps), level N`. A korábbi változatokkal készült
felvételeket a mért hosszukkal indexeli; a fájljaikat nem írja át.

A FLAC forrásokat a mintaszámuk alapján is időzíti (`-af asetpts=N/SR/TB`,
akkor is, ha egy profil Opusra kódolja őket). Az FFmpeg időbélyeg-javítása
minden lánchatáron egy FLAC keretnyi (4096 minta, 44,1 kHz-en 93 ms)
médiaidőt elveszít, miközben minden mintát kiír, ezért a médiaóra és a
szegmenslista címváltásonként kb. 0,09 s-mal lemaradt a hangtól (óránként 45
címváltású állomáson kb. 4 s-mal): a szegmensek túl korán kerültek az
idővonalra, az egymást követők átfedték egymást, és a hosszú futások továbbra
is „media clock diverged” hibával értek véget. A 349 másodperces felvételen a
szegmenslista most 349,32 s-nál ér véget, ahol a dekódolt hang (korábban:
349,04 s), azonos PCM MD5-tel. Egy teszt 30 láncot rögzít, és ellenőrzi, hogy
a szegmenslista ott ér véget, ahol a hang (korábban 2,7 s-mal előbb). Más
láncolt Ogg forrásokat (Vorbis, Opus) másol, ezeken ezt a hatást nem mértük.

A szintetikus tesztek ellenőrzik a profilok döntéseit, a kimeneti kodeket,
a beszédprofilok monó csatornáját és hogy a 128k zenei profil az adott
zajmintán nagyobb fájlt készít a 64k profilnál. Ez nem hallásos
minőségértékelés. Az automatikus törlést lásd: [Megőrzés és tárhelyfigyelés](#megőrzés-és-tárhelyfigyelés).

### Megszakítások és sérülés elleni védelem

A felvétel önálló szegmensfájlokból áll, ezért egy hiba legfeljebb az éppen
írt szegmenst érinti, a korábbiakat soha. A rögzítő:

- minden csomagot azonnal átad az operációs rendszernek (Ogg/Opus/Vorbis
  esetén 0,5 másodperces lapokkal), így az FFmpeg leállása vagy kilövése
  után a félkész szegmens a megszakításig olvasható marad;
- a lezárt szegmenst indexelés előtt `fsync`-kel lemezre írja, és az
  SQLite `synchronous=FULL` módban fut, így áramszünet után sem maradhat
  indexelt, de üres fájl;
- leálláskor, adásvégen, újracsatlakozáskor és induláskori helyreállításkor
  „menti” a futás végét: a lezárt, de az utolsó időellenőrzés után végződő
  szegmenst indexeli, a félkész szegmens olvasható részét pedig külön
  `salvaged-*.ext` fájlba másolja (az eredeti fájlt nem módosítja) és azt
  indexeli. Korábban minden leállás után az utolsó szegmens kimaradt az
  idővonalból. Ha a médiaóra a végén már nem volt megbízható (például egy HLS
  forrás a tűréshatárnál hosszabb szünete után), az utolsó szegmenst ugyanígy,
  az utolsó megbízható időpontig másolja át;
- Linuxon a kernellel leállíttatja az FFmpeget, ha az OASA folyamata szabályos
  leállítás nélkül szűnik meg (`kill -9`, memóriahiány, összeomlás), így nem
  marad árva folyamat, amely a következő indítás mellett tovább rögzítene. Más
  rendszeren az ilyen FFmpeget kézzel kell leállítani.

Azt a rögzítőt, amelynek a fájljai `OASA_STALL_TIMEOUT` ideje (alapértelmezés
`45s`, `20s`–`10m`) nem nőnek, az OASA leállítja, és újra csatlakozik. Ez arra a
forrásra való, amely használható hang nélkül is kapcsolatban marad; az elnémuló
forrást az FFmpeg saját hálózati időkorlátja ettől függetlenül kb. 15 másodperc
után lezárja.

A mentett szegmensek az idővonalon `salvaged` jelölést kapnak, lejátszhatók
és kivághatók, de nem számítanak igazoltan lezártnak, ezért eredeti
szegmensként nem tehetők közzé. Időzítésük legfeljebb 2 másodperccel
nyúlhat túl az utolsó tartósan mentett médiaidőn; az ennél tovább tartó
szegmensből csak az eddig az időpontig tartó hangot indexeli, mentett
időhorgony nélkül pedig a rögzítő semmit nem indexel találgatással.
Régi `.m4a` (MP4) félkész szegmens nem menthető, ezért új AAC-felvétel
ADTS `.aac` tárolót használ; a meglévő `.m4a` fájlok olvashatók maradnak.

Egy lezárt szegmens indexelése meghiúsulhat: az adatbázis zárolt, vagy a
fájl nem vizsgálható, illetve a hossza ellentmond a szegmenslistának. A
sikertelen szegmenst exponenciális várakozással (1 s, 2 s, 4 s … legfeljebb
egy perc) próbálja újra, nem másodpercenként. Csak a fájlra vonatkozó hiba
számít ellene: a szegmenslistának ellentmondó hossz, olvashatatlan
csomagidőzítés, vagy egy rendben véget ért ffprobe-futás, amelynek hibaüzenete
a fájlt nevezi meg. A hiányzó vagy hibás ffprobe (például FFmpeg-frissítés
közben hiányzó megosztott könyvtárak, 127-es kilépési kód), az összeomlás vagy
jelzés, az időtúllépés és az olyan rendszerhibák, mint a „Resource temporarily
unavailable”, csak újrapróbálást váltanak ki, így az ilyen szegmenst indexeli,
amint az ffprobe ismét működik. A tartalma miatt 6-szor sikertelen fájlt az okkal együtt a `go_unindexable_segments` táblába jegyzi;
ezután (a helyreállítás sem) vizsgálja újra, hacsak a fájl nem változik (a
korábbi verziók által lánchatár miatt feladott Ogg-fájlokat újra megpróbálja), az
idővonal (`unindexable` a `/api/timeshift/timeline` válaszában, sorok a
szegmenstáblázatban) pedig mutatja az idejét, a fájlt és az okot. Egy futás
végén (leállítás, folyam vége, újracsatlakozás) a végső indexelést és mentést
zárolt adatbázis esetén kb. 15 másodpercig újrapróbálja. Ami így sem sikerül
(hosszabb zárolás, hibás ffprobe, betelt lemez), azt az állomás további
rögzítése közben 5 s, 10 s, 20 s … múlva, legfeljebb 10 percenként, valamint a
következő indításkor újra megpróbálja. Az SQLite
tranzakciók `IMMEDIATE` módban indulnak, így a zárolás miatt várnak, nem
hibáznak. Ez a Telegram-parancsokra is érvényes; a `/top` és a `/plays`
parancsra, amelyek akár 2 másodpercig olvassák a műsorszám-statisztikát, a
szerver még a parancs tranzakciójának megkezdése előtt válaszol, így ezek nem
tartják az írási zárat, és nem késleltetik az indexelést.
Induláskor a helyreállítás minden olyan szegmenst indexel, amelyet
egy korábbi futás indexeletlenül hagyott, valamint a futások mentett végét, ha
egy biztonsági mentésből visszaállított vagy új adatbázis nem ismeri. Azokat a
szegmenseket, amelyek fájlja már nem létezik, csak megszámolja a
kiszolgálónaplóban. Kihagyja a már véglegesített, változatlan szegmenseket,
valamint a távoli tárhelyről letöltött másolatokat az olyan futáskönyvtárban,
amelyben nincs más fájl. Az olyan csatlakozási kísérletek könyvtárait, amelyek
nem kaptak hangot, eltávolítja.

### Régi FLAC-szegmensek helyreállítása

A régi FLAC-szegmensek fejléce hiányos lehet, ezért a lejátszó nem tudja
megállapítani az időtartamukat. Az `oasa repair-flac` alapértelmezésben csak
próba: a beállított adattárban felsorolja azokat a lezárt, indexelt `.flac`
szegmenseket, amelyek a `recordings/` könyvtáron belül vannak, még nincsenek
véglegesítve vagy mentve, és nincs feltöltési vagy távoli tárolási előzményük.
A szokásos OASA-folyamatzárat használja, és nem fut, ha a szolgáltatás már
használja az adattárat. Az FFmpeg és az ffprobe útvonala ugyanaz, mint a
workernél, a beállítások oldalon mentett is. Kihagyja a hiányzó védelmi
táblákat, a bizonytalan időbélyegeket, a felvételi gyökéren kívüli útvonalakat, a szimbolikus
hivatkozásokat, valamint a feltöltési, ellenőrzési, mentési vagy indexelési
hibaelőzményeket. Az egyes vizsgálatok legfeljebb két percig tartanak; az
időtúllépést a parancs hibaként jelzi.

A próba eredményének áttekintése után, leállított szolgáltatás mellett futtassa
az `oasa repair-flac --apply` parancsot. A program önálló, veszteségmentes
másolatokat ír a `repair-flac/segment-ID.flac` könyvtárba; megőrzi a forrás
módosítási idejét, és ahol az FFmpeg támogatja, átmásolja a tároló
metaadatait. Ellenőrzi a FLAC-kodeket, az önálló kezdést és időtartamot, a
dekódolt PCM SHA-256-egyezését, valamint telepített `flac` program esetén a
`flac -t` ellenőrzést. A kimenet ideiglenes fájlba készül, majd a program
meglévő fájl felülírása nélkül teszi közzé. Az eredeti felvételeket és az
adatbázis indexét nem cseréli le és nem módosítja. Ezért a másolatok nem
jelennek meg az archívum idővonalán; külön ellenőrzés és igazolt mentés után,
offline karbantartási terv részeként kezelje őket. A tárolócímkék FFmpeg-
verziók között eltérhetnek, a parancs pedig nem találja meg az OASA-adatbázison
kívüli feltöltéseket és ellenőrzéseket.

Újracsatlakozás után a szerver csatlakozási löketje visszajátszhat olyan
hangot, amelyet az előző futás már rögzített, így a két futás szegmensei
átfedik egymást. Azt a szegmenst, amelyet egy másik legfeljebb 0,5 s
kivételével lefed, `duplicate` (ismétlődő) jelölést kap: eltűnik az
idővonalról, a részletekből és az összegekből, a fájlja megmarad, amíg a
megőrzés nem törli. Ha a kettő kölcsönösen lefedi egymást, a véglegesített
(ellenőrzött) szegmens marad meg a mentett helyett, azon belül a hosszabb.
Részleges átfedésnél, akármekkora is, mindkét szegmens megmarad, így a csak az
egyikükben meglévő hang soha nem rejtődik el; az idővonal `total_duration_sec`
értéke az átfedő időt egyszer számolja.

A szegmensek nem hordoznak címkéket a forrásból: a rögzítő kapcsolata nem kér
beágyazott ICY-címeket, és az FFmpeg nem másol forrás-metaadatot, így a
csatlakozás pillanatának címe többé nem kerül bele minden szegmensbe.

Korlátok: áramszünetkor az utolsó, még le nem zárt szegmensnek az a része
elveszhet, amely csak az operációs rendszer gyorsítótárában volt; a
kapcsolat megszakadása és az újracsatlakozás közti adás nem pótolható
(az idővonalon hézag marad); a merevlemez vagy fájlrendszer meghibásodása
ellen csak a mentés véd.

Az ICY StreamTitle-t külön kapcsolat figyeli; a két kapcsolat pufferelése
eltérhet, ezért az időzítés hozzávetőleges. A történeti cím csak igazolt
metaadat-lefedettségen belül jelenik meg. Külső felismerés
nincs megvalósítva; sok adó egyáltalán nem szolgáltat címet. A nyers cím
és a felismerhető előadó/cím a naplóban marad. A részlet megosztási linkje
lejáró bearer titok: bárki letöltheti, aki megszerzi. Ne ossza meg
bizalmas tartalomhoz jogosulatlanokkal.

### Műsorszám-statisztika

Opcionális statisztika arról, hányszor szól ugyanaz a műsorszám. Semmi sem
kerül kiszámításra, amíg az `OASA_TRACK_STATS` beállítás (Beállítások →
Műsorszám-statisztika, alapból kikapcsolva; mentéskor azonnal érvénybe lép)
**és** az állomás saját
kapcsolója nincs bekapcsolva. Az adminisztrátorok a „Statisztika” panelen
(„Az állomás statisztikai beállításai”) kapcsolhatják be egy állomásra; a
többi felhasználó csak a bekapcsolt állomásokat látja. A statisztika minden
címet tároló állomáson működik, a tárolt címváltozásokból; a hangra nincs
szüksége.

A lejátszások számlálása:

- Minden címváltozás egy lejátszást indít, amely a következő változásig
  tart. Ugyanannak a műsorszámnak az ismételt bejelentése folytatja azt.
- Csak a számláláshoz a címek egységesítésre kerülnek: Unicode NFC,
  kis- és nagybetűk összevonása (ß → ss és a záró szigma is), szóközök
  összevonása, a kötőjelek (–, —) és az aposztrófok (’) egységesítése. Az
  előadó és a cím az egyes címekkel tárolt szétválasztás (az állomás
  címsorrendjét követi, a nem egyértelmű szöveg előadó nélküli cím); a
  szétválasztás nélkül tárolt régebbi címek az első „ - ” mentén, az állomás
  címsorrendje szerint válnak szét. A nyers szöveg sosem változik, a
  táblázatok a sugárzott formájában mutatják.
- A cím végi kiegészítések, például „(Radio Edit)”, „[Clean]”, „(Explicit)”,
  „(2011 Remaster)” vagy „- Remastered 2011” nem számítanak (állomásonkénti
  kapcsoló, alapból bekapcsolva). A „(Live)”, „(Remix)” és hasonlók a cím
  részei maradnak, mert más felvételek.
- Az üres és a „no title” bejegyzések lezárják az előző műsorszámot, és nem
  számítanak. A lejátszás a tárolt hossza végén is véget ér, a címkapcsolat
  kimaradásánál pedig ott, ahol a címet utoljára igazoltuk. A kapcsolat
  rögzítése előtt tárolt címek a következő címig tartanak.
- A statisztikának saját kizárási listája van (`track_stats_ignore`), amelyet
  csak a statisztika panel szerkeszt, és amely megmarad, amikor az
  `OASA_STATIONS` egy deklarált állomás címbeállításait visszaállítja. Az
  állomás címkizárási listájára (`title_ignore`) illeszkedő vagy kizártként
  tárolt címek szintén sosem számítanak. A statisztika listája (legfeljebb 20,
  egyenként legfeljebb 200 karakteres
  reguláris kifejezés, soronként egy) kiszűri az állomásazonosítókat, a
  jingle-öket, a reklámokat vagy a híreket. A kifejezések RE2 szerintiek
  (lineáris idejűek), és a nyers címre illeszkednek a kis- és nagybetűk
  megkülönböztetése nélkül, például `^Station ID` vagy `hírek$`. Az illeszkedő
  bejegyzés is lezárja az előző műsorszámot.
- A legrövidebb hossznál (alapból 60 mp, 0–3600) rövidebb lejátszások nem
  számítanak. Az ennél rövidebb ideig megszakított műsorszám (A → B → A
  váltakozás) egyszer számít.

Mérőszámok az elmúlt 24 órára, 7 vagy 30 napra, az összes adatra vagy UTC-
napok egyéni tartományára: lejátszások műsorszámonként, első és utolsó
lejátszás, az egymást követő lejátszások kezdete közötti átlagos és
legrövidebb időköz (rotáció), a legtöbbet játszott előadók, a különböző
műsorszámok száma és a 10 legtöbbet játszott aránya, lejátszások UTC-
naponként és a nap órái szerint az állomás időzónájában (beágyazott
diagram, szöveges alternatívával). A „Lejátszások megjelenítése” egy
műsorszám lejátszásait sorolja fel időponttal; a „Megnyitás az idővonalon”
az archívumot az adott pillanatnál tölti be. A táblázatok CSV- vagy
JSON-formátumban letölthetők.

API bejelentkezett felhasználóknak:

- `GET /api/stations/{id}/track-stats?period=24h|7d|30d|all` vagy
  `?from=ÉÉÉÉ-HH-NN&to=ÉÉÉÉ-HH-NN` (UTC-napok, a `to` bezárólag, vagy RFC
  3339 időpontok), `&limit=` (1–100, alapból 20), `&format=csv` vagy
  `&format=json&download=1` mellékletként.
- `GET /api/stations/{id}/track-stats/plays?key=…` ugyanazokkal az időszak-
  paraméterekkel: egy műsorszám lejátszásai, a legújabb elöl.
- `GET /api/track-stats/settings`, adminisztrátoroknak pedig
  `POST /api/stations/{id}/track-stats/settings` ezzel:
  `{"enabled","strip_qualifiers","min_seconds","ignore":[…]}`; a kihagyott
  mezők megtartják a mentett (vagy az alapértelmezett) értéküket.
  A kikapcsolt állomás 409-cel válaszol. Az `all` legfeljebb a legutóbbi
  3700 UTC-napot (nagyjából tíz évet) fedi le, és ugyanez a korlát az egyéni
  tartományra is. Egyszerre legfeljebb két statisztika kerül kiszámításra; a
  további kérések várakoznak, 30 másodperc után pedig 503-as választ kapnak.

Telegram: a `/top ID [24h|7d|30d]` a 10 legtöbbet játszott műsorszámot
sorolja fel (alapból 7 napra); a `/plays ID SZÖVEG` megmutatja, mikor szólt
legutóbb az elmúlt egy évben a leginkább egyező műsorszám (legfeljebb
10 alkalom, állomásidőben). A bot olvassa a gyorsítótárat, de sosem írja, és
legfeljebb nagyjából két másodpercet fordít a még nem gyorsítótárazott
napokra; ezen túl arra kéri, hogy egyszer nyissa meg a statisztikát a webes
felületen (a `/plays` esetén „Összes” időszakkal), ami feltölti a
gyorsítótárat.

Tárolás: a teljes, lezárult UTC-napok állomásonként és naponként
gyorsítótárba kerülnek (`go_track_stats_daily`: egységesített kulcs,
lejátszások, első és utolsó lejátszás, legrövidebb időköz; valamint
`go_track_stats_days`); az aktuális és a részleges napok igény szerint
kerülnek kiszámításra. A gyorsítótárazott nap újraszámításra kerül, ha a
címváltozásai, az előtte vagy utána következő 20 változás (ezek döntenek az
éjfélen átnyúló lejátszásokról) vagy az állomás számlálási szabályai
változnak, és törlődik,
ha a változásai már nincsenek meg, vagy az állomás statisztikáját
kikapcsolják. A gyorsítótár sosem tárol többet, mint a címtábla.
Korlátok: a címek csak olyan jók, amilyeneket az állomás küld, és az
időzítésük közelítő (lásd fent); a „ - ” menti szétválasztás tévedhet, ha az
előadó vagy a cím maga is tartalmaz „ - ” részt.

## Műsorújság (EPG)

A műsorújságból tudja az OASA, melyik adás mikor ment. Ezzel egy adás az
elejétől lejátszható, a műsorújságból vett címmel részletként kivágható,
megjelenik a Telegramon (`/programmes`, `/programme_clip` és `/now`), valamint
a napi archívum jegyzetében és Archive.org-leírásában. A forrásokat az adminok
az **Állomások → Műsorújság-források** alatt kezelik; egy állomásnak legfeljebb
20 forrása lehet. Amíg nincs forrás, semmi sem töltődik le.

**Forrástípusok** (mindegyikhez egy példa; a `config` az API és az
`OASA_STATIONS` JSON-ja):

- **Az állomás weboldala (schema.org)** – `jsonld`: a lap
  `application/ld+json` blokkjaiból olvassa a `BroadcastEvent`, `Event`,
  `PublicationEvent`, `Episode`, `RadioEpisode` és `TVEpisode` adatokat (a
  `@graph`-on belül is):
  `{"kind":"jsonld","url":"https://radio.example/schedule"}`.
- **Naptárcsatorna (iCalendar)** – `ics`: VEVENT-ek `DTSTART`, `DTEND` vagy
  `DURATION` mezővel, `TZID` időzónákkal, valamint `FREQ=DAILY` vagy `WEEKLY`
  `RRULE` (`INTERVAL`, `BYDAY`, `COUNT`, `UNTIL`) és `EXDATE`; az egész napos
  események kimaradnak, más ismétlődésből csak az első alkalom marad (a teszt
  figyelmeztet): `{"kind":"ics","url":"https://radio.example/shows.ics"}`.
- **Weboldal kinyerési szabályokkal** – `html`: reguláris kifejezések (RE2,
  lineáris idő) választják ki az adásblokkokat, azon belül a kezdést, a
  végét, a címet, a leírást és a linket; minden szabály az első rögzítő
  csoportját vagy a `v` nevű csoportot használja, és az eredményből a
  HTML-címkék törlődnek. A visszafelé lépő órák a következő napra kerülnek; a
  hiányzó vég a következő kezdés. A címben a `{date}` (vagy `{date:20060102}`,
  Go-formátum) helyére a mai naptól `OASA_EPG_DAYS_AHEAD` napig minden nap
  dátuma kerül, legfeljebb 15 lap:
  `{"kind":"html","url":"https://radio.example/schedule/{date}","config":{"item":"(?s)<li class=\"show\">(.*?)</li>","start":"<time>(\\d\\d:\\d\\d)</time>","title":"<h3>(.*?)</h3>","time_layout":"15:04","timezone":"Europe/Budapest"}}`.
- **XMLTV-műsorújság** – `xmltv`: cím vagy fájl az `<OASA_STORAGE>/epg/`
  mappában (sima vagy `.gz`; szimbolikus link nem fogadható el), a `channel`
  azonosítóval és opcionálisan az előnyben részesített nyelvvel (`language`).
  A **Forrás tesztelése** gomb kilistázza a műsorújság csatornáit, így
  választani lehet. A nagy fájlokat folyamként dolgozza fel (legfeljebb
  128 MiB):
  `{"kind":"xmltv","url":"https://guide.example/guide.xml.gz","config":{"channel":"radiox.hu","language":"hu"}}`.
- **Stream-címek szabályokkal** – `stream`: a már tárolt ICY-címekből
  származtat adásokat. `span` módban az adás addig tart, amíg az egymást
  követő címek illeszkednek; `marker` módban a következő, más címet adó
  jelölőig. Mindkettő véget ér, ahol a címfigyelés megszakad (hézag vagy
  újrakapcsolódás), és `max_minutes` (alapból 240) után. A cím a szabály
  sablonja (`$1` stb.) vagy az illeszkedő szöveg:
  `{"kind":"stream","config":{"rules":[{"pattern":"^MOST: (.+)$","title":"$1","mode":"marker"}]}}`.
  Az utolsó 48 órát (`backfill_hours`, legfeljebb 168) percenként újraszámolja,
  így a szabályváltozás erre is érvényes.
- **HLS stream időzített címkéi (ID3)** – `hls_id3`: amíg az állomás HLS
  streamet rögzít, az OASA minden szegmens elején olvassa az időzített
  ID3-címkéket (packed audio vagy MPEG-TS): `TIT2`, `TPE1` és
  `TXXX:<leírás>`. A választott `frame` adásokká válik (`TXXX` esetén szabály
  nélkül minden új érték egy adás). Számcímeket ez az olvasó nem tárol: az
  állomás saját címkapcsolata a HLS-címkéket is olvassa, és egyedül az írja
  őket (a régebbi beállítások `track_titles` mezője elfogadott, de hatástalan):
  `{"kind":"hls_id3","config":{"frame":"TXXX:programme"}}`.

**Időzónák:** az eltolás nélküli időket (órák, lebegő iCalendar-idők, eltolás
nélküli XMLTV és JSON-LD) a forrás időzónájában, ennek híján az állomáséban,
végül UTC-ben értelmezi. Az XMLTV-időben eltolás helyett zónanév is állhat:
ennek az időzónának a nevei, valamint az UTC, GMT, WET, WEST, BST, CET, CEST,
EET, EEST és MSK érthetők; más névvel az adás kimarad, nem pedig rossz időre
kerül, ezért például EST-t használó műsorújságnál állítsa be a forrás
időzónáját. Az API, az idővonal és a Telegram napjai UTC-napok.

**Oldalkódolások:** a weboldalak és naptárak UTF-8-ként olvasódnak be, vagy ha
a `Content-Type` fejléc, illetve egy `<meta>` elem azt mondja, ISO-8859-1,
ISO-8859-2, windows-1250, windows-1251 vagy windows-1252 kódolással. Más
kódolásnál az ASCII-n kívüli betűk elvesznek: a **Forrás tesztelése**
figyelmeztet erre, a cím nélkül maradt forrásnál pedig ez látszik hibaként.

**Meghirdetett és megfigyelt idők:** a meghirdetett adások úgy kerülnek
tárolásra, ahogy a műsorszolgáltató közzétette őket; a megfigyelteket
megfigyeltként jelöli (a felület dőlt betűvel mutatja). A felvételi idők
érkezési becslések, gyakran 10–60 másodperccel az adás mögött; automatikus
javítás nincs. Az `OASA_EPG_CLIP_PADDING` (alapértelmezés 0, 0–600 másodperc)
ráhagyást ad minden olyan adás elé és után, amelyből a **Részlet létrehozása**
gomb vagy a bot készít részletet; a ráhagyásról is kell felvétel. A részlet-API
kérése saját `pad_before` és `pad_after` értéket is megadhat (0–600 s), a
részletűrlap pedig kézzel igazítható.

**Összefésülés:** minden forrásnak prioritása van (1–1000, a kisebb nyer;
alapból 50 a megfigyelt és 100 a meghirdetett forrásoké). Átfedésnél egy adás
kimarad az összefésült nézetből, ha több mint fele jobb források adásaival
fedi egymást. A `GET /api/epg/programmes?all=1` minden sort visszaad.

**Frissítés:** a weboldal-, iCalendar- és XMLTV-források `OASA_EPG_REFRESH`
szerint (alapból 6 óra, 15m–168h) vagy a forrás saját időközével töltődnek le;
alapból percenként legfeljebb 4 forrás, egyszerre egy kérés (az
`OASA_EPG_PARALLEL` mindkettőt legfeljebb 8-ra emeli). A kérések feltételesek
(ETag, Last-Modified), a változatlan tartalmat a SHA-256 hash alapján
átugorja, de csak ugyanazon a napon (a forrás időzónájában): az éjfél vagy az
`OASA_EPG_DAYS_AHEAD` módosítása utáni első frissítés a teljes dokumentumot
beolvassa, így a sosem változó naptár, heti műsorújság vagy napi oldal is
tovább tölti a következő napokat. Ha egy ilyen dokumentumban ezekre a napokra
már nincs adás, a forrásnál a „nem található adás” hiba látszik. Két,
azonos XMLTV-című forrás egy letöltésen osztozik. A frissítés közben mentett
módosítás az érvényes: a futó frissítés eredménye elvész, és a forrás újra
beolvasásra kerül. A frissítés
csak a még el nem kezdődött, az új adatok időtartományába eső meghirdetett
adásokat cseréli; a múltbeli és elkezdődött adások sosem törlődnek, az üres
vagy hibás eredmény pedig semmit sem változtat (a forrás hibájaként látszik).
Hiba után 15 perctől duplázódó, legfeljebb `OASA_EPG_RETRY_MAX` (alapértelmezés
`24h`, `15m`–`168h`) hosszúságú várakozás következik.

A `{date}` nélküli, csak órákat megadó `html` forrás oldalát az aznapi
műsorrendként olvassa be. Éjfél után ez még az előző napi oldal lehet: az
adásai addig a mai naphoz tartoznak, amíg a webhely le nem cseréli az oldalt,
és a forrás nem frissül. Az előző szabály egyetlen kivételeként a megváltozott
oldal ilyenkor az általa felsorolt órákban a már elkezdődött adásokat is
lecseréli, kivéve azokat, amelyekhez összefoglaló, fordítás vagy válasz van
tárolva. Használjon `{date}`-et, ahol a webhely kínálja, vagy rövid frissítési
időközt.

**Forrás törlése:** az adásai megmaradnak (a forrás nevével listázva), csak a
megfigyelései törlődnek. A tárolt adások törléséhez jelölje be a lehetőséget a
megerősítésben, és adja meg a jelenlegi jelszavát. Az `OASA_STATIONS`-ban
megadott források a felületen nem szerkeszthetők és nem törölhetők, csak be-
és kikapcsolhatók, illetve a prioritásuk módosítható; ha egyet kivesz az
`OASA_STATIONS`-ból, kikapcsolódik.

**A felületen:** az Archívum rész a betöltött nap adásait mutatja a
**Lejátszás az elejétől** (az adás első rögzített hangjától), a **Részlet**
(kitölti a részletűrlapot) és adminoknak a **Részlet létrehozása** gombbal.
A nem teljesen rögzített adás egészben nem vágható ki: ilyenkor az űrlapba a
első rögzített része kerül, az első hiányig. A vizuális idővonal saját sávban
mutatja az adásokat.

**Adatvédelem és biztonság:** a források csak nyilvános internetcímekről
olvashatók, hacsak nincs beállítva az `OASA_EPG_ALLOW_PRIVATE` (🔒 beállítás);
minden kapcsolatot ellenőriz, az átirányításokat is. A lapokat csak olvassa,
a kérésen kívül semmit sem küld. A forráscímek szolgáltatói tokent
tartalmazhatnak, ezért csak az adminok látják őket, és a hibaüzenetekben sem
szerepelnek. Az adások címe és ideje (a leírásuk nem) megjelenik a napi
elemek nyilvános Archive.org-leírásában; a pontosságért és a műsorrend
újraközléséért az üzemeltető felel, és egyes szolgáltatók feltételei tiltják
az automatikus letöltést. Az OASA nem tartalmaz forrásokat.

**Költség:** a 6 órás, feltételes kérésekkel végzett frissítés forrásonként
naponta néhány kis kérés. A HLS ID3 rögzítés közben szegmensenként egy
tartománykérést (64 KiB) jelent; a tartományt figyelmen kívül hagyó szerver
többet küld, mielőtt a kapcsolat bezárul.

**Korlátok:** a HTML-szabályok törékenyek, a webhely változásakor elromlanak
(a forrás mutatja az utolsó hibát és darabszámot, a tesztgomb segít); az
iCalendar-ismétlődésekből csak a fenti részhalmaz támogatott; az
`EXT-X-PROGRAM-DATE-TIME` nincs használva, így a HLS-idők a felvétel óráját
követik; titkosított HLS nem támogatott; helyi hálózaton lévő HLS-állomás
ID3-olvasásához `OASA_EPG_ALLOW_PRIVATE` kell. Minden feldolgozó csak
mintafájlokkal és helyi tesztszerverekkel van tesztelve; valódi állomás
műsorújságát a fejlesztés során nem használtuk.

### Médiaóra és löketszerű források

A rögzítő egy futáshoz tartozó horgonnyal helyezi el a hangot az UTC
idővonalon, és az FFmpeg minden haladásjelentését (0,5 másodpercenként)
összeveti vele. Ha a médiaóra és a valós idő egy tűréshatárnál jobban
eltávolodik, a futás „media clock diverged” hibával véget ér, és a későbbi
hangot az újracsatlakozásig nem indexeli. A források különbözőképpen
szállítják a hangot: az Icecast MP3/AAC folyamatosan, az élő HLS egyszerre egy
médiaszegmenst (jellemzően 6 s-ot, lejátszási lista frissítése után), az Ogg
FLAC kb. 0,4 másodperces lapokban, hálózati ingadozással. Két szállítás között
a médiaóra áll, a valós idő viszont halad, ezért a korábbi rögzített ±1,5 s
miatt a HLS és az Ogg FLAC néhány szegmensenként újracsatlakozott (élő teszt:
20 perc alatt HLS-streamenként kb. 30, Ogg FLAC-nál 17 újracsatlakozás).

Ha a gép vagy a hálózat néhány másodpercre megáll, a hang a kapcsolatban várakozik,
és késve érkezik meg. A lemaradt futásnak ezért 10 másodperce van a
felzárkózásra, mielőtt véget érne. Addig a rögzítő nem ment új időhorgonyt, így a
valóban elveszett hang továbbra is lezárja a futást, és soha nem kap hibás időt.

A tűréshatár most a forrás megfigyelt szállítási szemcsézettségét követi:
minden olyan haladásjelentésnél, amelyben a médiaidő előrelépett, a médialépés
és az előző előrelépés óta eltelt idő közül a kisebbet; az utolsó 16 közül a
legnagyobb számít. Azt a jelentést, amelyben a médiaidő nem lépett előre, nem
ellenőrzi (a szállítást abbahagyó forrást a leállás-időkorlát fogja meg). A
tűréshatár 1,5 s, plusz a szemcsézettség 0,5 másodperces jelentési időközön
felüli részének kétszerese, legfeljebb 30 s: folyamatos forrásnál 1,5 s,
6 másodperces HLS-szegmenseknél kb. 12,5 s, Ogg FLAC-nál kb. 2,5–3,5 s. A
csatlakozási löket (gyors egymásutánban nagy lépések) és a felzárkózás
nélküli elakadás (hosszú várakozás után kis lépés) finom szemcsézettségnek
számít, így egyik sem tágítja a tűréshatárt. A valóban elcsúszó órát továbbra
is észleli: az elveszett hangot, amint az eltérés meghaladja a tűréshatárt, a
valós időnél lassabb forrást pedig, amikor az eltérése odáig nő (6 másodperces
HLS-nél legfeljebb kb. 12 s késést fogad el). A tesztek valódi HLS
(radiorecord.ru, egyenként 235 s) és Ogg FLAC (danubiusradio.hu, 210 és 330 s)
folyamokból rögzített haladásjelentés-sorozatokat játszanak vissza, amelyeket a
rögzített tűréshatár másodpercek vagy percek alatt elutasított, és ellenőrzik,
hogy ugyanezeket 35 s vagy 20 s (Ogg FLAC-nál 5 s) beinjektált hangvesztéssel
vagy 10%-kal lassabb órával elutasítja.

Korlát HLS esetén: a tűréshatáron belüli hangvesztést, például egyetlen 6 s-os
médiaszegmensét, az óraellenőrzés nem észleli. Közvetlenül egy kézbesítés után
az eltérés jogosan egy szegmensnyi időn belül vándorol, mert az FFmpeg
lejátszásilista-újratöltései mindig kicsit később történnek (a rögzített
sorozatokban 200 s alatt 0,6 s-ról 2,9 s-ra nőtt), amíg egy újratöltés két
szegmenst nem hoz, így egy szigorúbb ellenőrzés az ép folyamokat is
újracsatlakoztatná. Ha az FFmpeg kihagy egy szegmenst, mert nem töltődött be
vagy kikerült a listából, az MPEG-TS időbélyegei vele együtt eltűnnek: a
médiaóra átugorja a hiányzó hangot, a szegmenslista mutatja a rést, és a
későbbi szegmensek a helyükön maradnak (egy helyi HLS-szerver hiányzó
szegmensével tesztelve). Csak az a forrás tolná el a futás hátralévő részét
legfeljebb kb. 12 s-mal, naplóbejegyzés nélkül, amelynek saját időbélyegei a
hiányzó hangon át is folytatódnak.

Csatlakozás utáni beálláskor a horgonyt elmozdító jelentés (a löket alatt
előresiető média) már nem számít nyugodtnak; korábban a háromnál több
jelentésre elnyúló löket közepén beállhatott a futás, és 4 másodperccel az
indulás után hibára futott.

## Átirat (beszédfelismerés)

Adminisztrátor kérhet átiratot egy legfeljebb 4 órás, hézagmentes archív
tartományról a webes felületen (Átirat szakasz), az API-n
(`POST /api/transcripts`) vagy a botban (`/transcribe ID KEZDET VÉG`). A
feladat tartós sorba kerül; a worker 10 perces részekben dolgozza fel,
minden kész rész szövegét azonnal menti, így megszakítás után a következő
résztől folytatja. Az eredmény a felületen TXT (UTC időbélyegekkel), SRT
és VTT (a tartomány elejéhez viszonyított időkkel) formában tölthető le;
a bot `/transcript FELADAT` paranccsal az első kb. 3500 karaktert mutatja.
Az átirat törlése a hangfelvételt nem érinti.

**Helyi motor (alapértelmezett, a hang nem hagyja el a gépet).** A
[whisper.cpp](https://github.com/ggml-org/whisper.cpp) `whisper-cli`
programját és egy ggml modellfájlt az üzemeltetőnek kell telepítenie, majd:

```sh
OASA_WHISPER_CLI=/usr/local/bin/whisper-cli
OASA_WHISPER_MODEL=/var/lib/oasa-models/ggml-small.bin
OASA_WHISPER_THREADS=4   # opcionális
```

A modell mérete és a hardver határozza meg a sebességet és a pontosságot;
nagyobb modell pontosabb, de lassabb és több memóriát igényel. Ezt a
fejlesztés során valódi whisper.cpp-vel és modellel nem mértük; mérje meg
a saját gépén egy rövid tartományon, mielőtt hosszú feladatokat indít.
A feldolgozás alapértelmezetten egyszerre egy feladaton fut (`OASA_TRANSCRIBE_PARALLEL`), de közben CPU-t vesz el a
rögzítéstől: transzkódoló állomások mellett korlátozza a szálak számát.
A mellékelt Docker-kép nem tartalmazza a whisper.cpp-t.

**Külső szolgáltató (csak kifejezett beállítással).** OpenAI-kompatibilis
`/v1/audio/transcriptions` végpont:

```sh
OASA_TRANSCRIBE_API_URL=https://szolgaltato.example/v1/audio/transcriptions
OASA_TRANSCRIBE_API_KEY=...   # titok, ne kerüljön verziókezelésbe
OASA_TRANSCRIBE_API_MODEL=...
```

Ilyenkor a kijelölt hang (16 kHz mono, 32 kbit/s MP3 részekben) a
szolgáltatóhoz kerül, aki látja a tartalmat és díjat számolhat fel.
Csak olyan felvételhez használja, amelynek ilyen feldolgozására jogosult.
A külső motort minden feladatnál külön ki kell választani és a felületen
megerősíteni; a bot soha nem használja. Átirányítást és nem HTTPS címet
nem fogad el. Újraindítás vagy leállítás után e fizetős szolgáltató feladata nem
folytatódik magától (`interrupted`), mert a folytatás ismét elküldi a
hangot; a helyi feladat automatikusan folytatódik.

Az `OASA_TRANSCRIBE_LANGUAGES` (alapértelmezés `hu,en,de`) azokat a nyelveket
sorolja fel, amelyeket az átiratűrlapok az „Automatikus” mellett kínálnak: 1–30
különböző, két- vagy hárombetűs kódot. Az az automatikus átírás, amely egy már
nem felsorolt nyelvet használ, megtartja azt.

Korlátok: a felismerés hibázhat, különösen zene, átfedő beszéd, gyenge
minőség vagy ritka nevek esetén; az időbélyegek a szegmensekéhez hasonlóan
becslések. A 10 perces részek határán egy szó kettéválhat. Hézagot
tartalmazó tartomány nem írható át (a hézag két oldalát külön kell kérni).
A sorban legfeljebb 20 várakozó vagy futó kézi feladat lehet. Az átiratok az
SQLite adatbázisban vannak, a mentés része; tartalmuk ugyanolyan
bizalmas, mint a hangé.

### Cloudflare Workers AI (ingyenes keret)

A harmadik motor a Cloudflare Workers AI `@cf/openai/whisper-large-v3-turbo`
modelljének küldi a hangot a REST API-n keresztül
(`https://api.cloudflare.com/client/v4/accounts/<id>/ai/run/@cf/openai/whisper-large-v3-turbo`).
Csak akkor kapcsol be, ha mindkét beállítás meg van adva:

```sh
OASA_WORKERS_AI_ACCOUNT=0123456789abcdef0123456789abcdef   # fiókazonosító, 32 hexadecimális karakter
OASA_WORKERS_AI_TOKEN=...   # titok: API-token kizárólag Workers AI jogosultsággal
OASA_WORKERS_AI_DAILY_NEURONS=9500   # opcionális, 0–10000
```

Árak 2026-12-10-i állapot szerint: a modell hangpercenként 46,63 Neuronba
kerül, a Workers Free csomag UTC-naponként 10 000 Neuront tartalmaz (kb. 214
hangperc). A Free csomagon a kereten felüli használat hibával leáll, és soha
nem kerül számlázásra. Az OASA ezen felül saját napi keretet vezet
(alapértelmezés 9500 Neuron, kb. 200 perc, biztonsági ráhagyással a becslési
hibákra): minden rész elküldése előtt hangpercenként 46,63 Neuront foglal le,
és ha a keret elfogyott, a feladat 00:00 UTC-ig vár (`daily_budget`). A 429-es
vagy „kapacitás túllépve” válasz nem számít bele; a feladat vár
(`rate_limited`, a szolgáltató Retry-After értékéig vagy 10 percig), majd
folytatódik. Az a rész sem számít bele, amelyet a Workers AI nem dolgozott fel:
elutasította a tokent vagy a modellt, nem jött létre kapcsolat, vagy a hangot
nem lehetett előkészíteni. Az ilyen feladat az ok megadásával hibára fut, és
adminisztrátor folytathatja. Az automatikus átírás által sorba állított feladat
nem fut hibára, ha a tokent vagy a modellt utasították el, vagy nem jött létre
kapcsolat: visszakerül a sorba, és az automatikus feladatok 10 percig (elutasítás
után egy óráig) a sorrend következő motorját használják vagy várnak
(`unavailable`). Ugyanez érvényes, ha a fizetős API nem érhető el. Ha a
Cloudflare jelzi, hogy az ingyenes keret elfogyott, az OASA
az aznapi keretet kimerültnek tekinti. A visszatérítések és helyesbítések
arra az UTC-napra kerülnek, amelyre a Neuronokat lefoglalta, így egy éjfél
után befejeződő kérés nem szabadít fel keretet az új napon. A hang 16 kHz mono 32 kbit/s MP3
formában, 10 perces részekben (egyenként kb. 2,4 MB) megy el, a kérés vagy az
állomás nyelvével. A token a beállítások oldalon csak írható, és soha nem
kerül naplóba; a hibaüzenetek sem tartalmazzák.

A hang csak akkor kerül a Cloudflare-hez, ha ez a motor be van állítva és
kiválasztják (kifejezetten vagy az alábbi automatikus sorrend szerint); a
webes felület ezt az Átirat szakaszban jelzi. E motor feladatai újraindítás
után maguktól folytatódnak (csak a félbemaradt rész megy el újra), a
fizetős API-val ellentétben.

**Valódi szolgáltatással nem tesztelt:** minden teszt hamis Workers AI
szervert használ; a fejlesztés során egyetlen kérés sem ment a
Cloudflare-hez. A kérés formája a közzétett API-dokumentációt követi; először
egy rövid tartománnyal próbálja ki.

### Motorsorrend

Az `OASA_TRANSCRIBE_ENGINES` (alapértelmezés `whisper-local,workers-ai`)
határozza meg, milyen sorrendben választ motort induláskor egy automatikus
feladat (`engine: "auto"` a `POST /api/transcripts` kérésben, „Automatikus” a
felületen, valamint az automatikus átírás minden feladata): az első beállított
motor nyer, amelynek van még kerete. A fizetős OpenAI-kompatibilis API
(`openai-api`) soha nem választódik ki automatikusan, kivéve ha itt szerepel
**és** `OASA_TRANSCRIBE_API_AUTO=true`; egyébként csak akkor fut, ha egy
kérésnél kifejezetten kiválasztják. Ha az egyetlen használható motor kerete
elfogyott, a feladat a napi nullázásig vár. Egyszerre
`OASA_TRANSCRIBE_PARALLEL` (1–8, alapértelmezés 1) feladat fut; az
`OASA_WHISPER_THREADS` mindegyikre külön érvényes. Ez a [szálak és
sebességkorlátok](#szálak-és-sebességkorlátok) egyik beállítása; a kapacitáspanel
munkakészletként mutatja.

Ha egy kérés pontosan ugyanarra a tartományra, motorra, modellre és nyelvre
vonatkozik, mint egy meglévő (nem hibás) feladat, az új helyett a meglévő
feladatot kapja vissza.

### Automatikus átírás

Minden állomásnak van automatikus átírási űrlapja az Átirat szakaszban
(alapértelmezetten kikapcsolva; csak adminoknak). Módok:

- `speech` (alapértelmezés): csak a helyi becslés szerint beszédnek ítélt
  részek;
- `programmes`: csak azok a műsorújság-adások, amelyek címe (vagy alcíme)
  tartalmazza valamelyik megadott címet, vagy kategóriája valamelyik megadott
  kategóriát (például `news, talk`); legalább egy megadása kötelező;
- `all`: minden.

A napi időablak a napszakot korlátozza (állomásidőben adható meg, UTC-ben,
az aktuális eltolással tárolódik, ezért óraátállításkor egy órával eltolódik;
azonos időpontok egész napot jelentenek). Csak a bekapcsolás után rögzített
hang kerül átírásra; az ütemező percenként nézi az új felvételeket,
legfeljebb egyórás lépésekben, ha legalább 10 perc új anyag van. Az állomás
bármely meglévő feladata (kézi vagy hibás is) által lefedett tartomány soha
nem kerül újra a sorba; a hibás feladatokat adminisztrátor folytathatja. Az
automatikus feladatoknak saját korlátjuk van (100); a 20 feladatos korlát csak
a kézi kérésekre vonatkozik. Az ütemező a leginkább lemaradt állomással kezdi,
így az állomások osztoznak a soron, ha a motor nem győzi a munkát.

**A beszédfelismerés becslés, nem osztályozó.** Az FFmpeg `silencedetect`,
`astats` (RMS-szint) és `aspectralstats` (spektrális laposság) szűrői 32 ms-os
keretekben mérik a 16 kHz-es mono hangot; minden 10 másodperces ablak 0–1
közötti pontszámot kap: 45% a szint szórásából (3 dB → 0, 9 dB → 1), 35% a
legalább 150 ms-os szünetek arányából (15% → 1) és 20% a spektrális
laposságból (0,05 → 0, 0,30 → 1). A metaadatok módosítják: −0,25, amíg
számcím látható, +0,10, amíg az adás üres címet küld, +0,20 beszédre utaló
kategóriájú adásban (news, talk, interview, hírek, beszélgetés, …). A legalább
`OASA_SPEECH_MIN_SCORE` (alapértelmezés 0,5) pontszámú ablakok összevonódnak
(legfeljebb 10 mp-es hézaggal), 2 mp ráhagyást kapnak, és legalább 15 mp
hosszúság esetén maradnak meg. Az `OASA_SPEECH_SILENCE_DB` (alapértelmezés
-40 dBFS) a szünet szintje. Az elemzés helyben fut, semmit nem küld el; a csak a
távoli célhelyen tárolt szegmenseket letölti hozzá. A nem olvasható hanggal egy
órán át újra próbálkozik (24 órán át, ha a letöltés nem sikerül), bármilyen régi
is; utána a még mindig olvashatatlan részek legfeljebb 10 perces darabokban
kimaradnak, és az ütemezés továbblép. Ezt a szervernapló, és egy napig az állomás
űrlapja is jelzi. Az a tartomány kézzel továbbra is kérhető. A felismerést csak
generált hangjel- és beszédszerű zaj-mintákkal teszteltük: a zenei aláfestésű
beszédet, a rapet vagy a nagyon dinamikus zenét tévesen ítélheti meg, ezért
állítsa be a küszöböket a saját állomásaihoz.

### Kimenetek, keresés és a napi jegyzet

- Feladatonként: TXT UTC-időbélyegekkel, csak szöveg, SRT, WebVTT és JSON
  (szakaszok UTC `start`, `end`, `text` és `confidence` mezővel; ez null, ha a
  motor nem adja meg: a Workers AI és az OpenAI-kompatibilis API megadja, a
  whisper.cpp nem).
- Naponként: a `GET /api/transcription/day?station_id=&date=ÉÉÉÉ-HH-NN` az
  összes feladat sorait adja összefésülve (átfedésnél a legújabb feladat nyer,
  a be nem fejezett csak a már elkészült részeire); `&download=1&format=txt|text|srt|vtt|json` esetén fájl, amelynek
  feliratidői a napi archív fájlbeli pozíciók, amely kihagyja a felvétel
  nélküli időt (a felvétel nélküli időben elhangzott sorok kimaradnak az
  SRT- és WebVTT-fájlból; ha a napról nincs felvétel, az idők 00:00 UTC-től
  számítanak). A szövegen belüli üres sorokat, amelyek idő előtt lezárnák a
  feliratot, eltávolítja.
- Az Archívum szakaszban „A nap átirata” panel lejátszás közben kiemeli az
  aktuális sort, és egy sor időgombja onnan indítja a lejátszást.
- A napi archív jegyzet ÁTIRAT (TRANSCRIPT) részt kap (UTC, pozíció a
  fájlban, szöveg), ha a napnak van átirata. Az Archive.org-ra (nyilvánosan)
  feltöltött jegyzet csak akkor tartalmazza, ha az állomás napi szabályában be
  van kapcsolva az Archive.org automatikus frissítés `late_transcripts`
  lehetősége, és a jogosultság meg van erősítve; e funkció nélkül (ebben a
  változatban) a feltöltött jegyzet soha nem tartalmaz átiratot. A helyi
  jegyzet mindig tartalmazza.
- Keresés: egyetlen mező (Keresés szakasz,
  `GET /api/search?q=&station=&from=&to=`, Telegram `/search SZÖVEG [ID]`; a
  záró számot csak akkor tekinti állomásazonosítónak, ha létezik ilyen
  állomás, a `/search "Apollo 11"` pedig a szövegben tartja)
  keres az átiratok mondataiban, a számcímekben és az adáscímekben (alcímmel
  és kategóriával). Minden szónak egyeznie kell; a legalább 3 betűs szavak a
  hosszabb szavakra is illeszkednek, az ékezetek nem számítanak. A találatok
  BM25 szerint, majd a legújabb elöl rendeződnek, kiemelt részlettel, az
  idővonalat az adott pillanatnál megnyitó hivatkozással
  (`/?station=&date=&t=`) és 3 másodperc ráhagyású részlet-tartománnyal. Egy
  szám teljes hossza akkor választható, ha már ismert, vagyis ha elkezdődött a
  következő cím; addig a tartomány egy perc. A bot
  az első 10 találatot mutatja, gombokkal a pillanat megnyitásához
  (hivatkozás, ha az `OASA_PUBLIC_URL` be van állítva) és az `OASA_CLIP_FORMAT`
  formátumú részlet
  készítéséhez (adminoknak). Az index SQLite FTS5, ha a program a
  `sqlite_fts5` címkével készült (a Dockerfile-ok és az install.sh így
  fordítanak), egyébként FTS4, az OASA által a legújabb 2000 találatra számolt BM25-tel
  (nagyon gyakori szavak régebbi találatai kimaradhatnak); váltáskor
  induláskor újraépül. A címek 30 másodpercenként kerülnek az indexbe.
- A motorállapot-panel mutatja a motorsorrendet, a helyi modellfájl meglétét,
  a mai Workers AI Neuronokat (felhasznált, maradék, perc) és a várólistát,
  a keretre vagy foglalt szolgáltatóra váró feladatokkal együtt
  (`GET /api/transcription/status`).

## Összefoglalók és fordítások (nyelvi modellek)

Az OASA nyelvi modellel összefoglalhatja és lefordíthatja az átiratokat, az
adásokat és a számlistákat. Amíg nincs beállított szolgáltató, minden ki van
kapcsolva, és az automatikus részek állomásonként is kikapcsolt állapotban
indulnak. Beállításcsoport: **MI**.

### Szolgáltatók

A szolgáltatókat az `OASA_LLM_PROVIDERS` sorrendjében próbálja (alapértelmezés:
`workers-ai,local`); az első beállított, kerettel rendelkező szolgáltató nyer.

1. **Cloudflare Workers AI** (ingyenes keret; beállítva ez az alapértelmezett).
   Az Átírás csoport `OASA_WORKERS_AI_ACCOUNT` és `OASA_WORKERS_AI_TOKEN`
   beállítását használja, tehát az összefoglalandó vagy fordítandó szöveg a
   Cloudflare-hez kerül. A csevegőmodell az `OASA_LLM_MODEL_WORKERS_AI`,
   alapértelmezésben `@cf/google/gemma-4-26b-a4b-it`; a
   `@cf/zai-org/glm-4.7-flash` is fut a Workers Free csomagban. Egyes nagy
   modellek az ingyenes csomagban 403-as hibát (5035) adnak: ilyenkor az OASA
   ingyenes modell választását javasolja, fizetős csomagot soha. A
   hitelesítési hibakódú 403 (10000, 9109) vagy a 401 ehelyett
   visszautasított tokenként jelenik meg: a tokennek nincs Workers AI
   jogosultsága. A 2026-12-10-én
   ellenőrzött árak (a Cloudflare árlapja 2026-12-09-i), Neuron millió bemeneti /
   kimeneti tokenenként: gemma-4-26b 9 091 / 27 273, glm-4.7-flash 5 500 /
   36 400, m2m100-1.2b 31 050 / 31 050. Az OASA minden hívás előtt becsült
   értéket foglal le (három bájt szövegenként egy token, plusz a válasz
   korlátja), utána a jelentett használattal helyesbít, és az átírással közös
   `OASA_WORKERS_AI_DAILY_NEURONS` napi keretet használja, így az összesen az
   ingyenes UTC-napi 10 000 alatt marad. Az OASA ártáblájában nem szereplő
   modellt szándékosan magas áron (50 000 / 100 000) foglalja. Ha a keret
   elfogyott, a munka `daily_budget` okkal 00:00 UTC-ig vár; 429-es vagy
   kapacitáshiba esetén később újrapróbálja. A külön fordítómodell
   (`@cf/meta/m2m100-1.2b`, `OASA_LLM_TRANSLATE_MODEL_WORKERS_AI`) elérhető,
   de nem olcsóbb az alapértelmezett csevegőmodellnél, és ismert forrásnyelvet
   igényel, ezért beállítása nélkül a csevegőmodell fordít.
2. **Helyi OpenAI-kompatibilis kiszolgáló**, például Ollama vagy a llama.cpp
   kiszolgáló: ingyenes és privát. `OASA_LLM_LOCAL_URL` (például
   `http://127.0.0.1:11434` vagy `http://127.0.0.1:8080/v1`) és
   `OASA_LLM_LOCAL_MODEL`. Csak visszacsatolási és privát cím fogadható el
   (a link-local címeket, például a 169.254.169.254-et, a felhős
   metaadat-szolgáltatásokat és a `.internal` neveket elutasítja), ezt
   minden kapcsolódáskor újra ellenőrzi (a streamkereső szabálya, fordítva),
   átirányítást nem követ. Az `OASA_LLM_LOCAL_CONTEXT` (alapértelmezés 8000,
   2000–1000000 token) az a bemenetméret, amelyre a hosszabb anyagot felosztja;
   nem lehet nagyobb annál a kontextusnál, amellyel a kiszolgáló a modellt
   futtatja. Az `OASA_LLM_LOCAL_TIMEOUT` (alapértelmezés `10m`, `1m`–`2h`) egy
   válasz leghosszabb várakozási ideje; videokártya nélküli kiszolgálónak az
   alapértelmezésnél több kellhet.
3. **Claude API** (Anthropic), nem kötelező és **fizetős**.
   `OASA_ANTHROPIC_API_KEY` (csak írható) és `OASA_LLM_MODEL_ANTHROPIC`
   (az alapértelmezett `claude-haiku-5-5` a legolcsóbb; a `claude-sonnet-5-5`
   erősebb). Csak akkor használható, ha az `anthropic` szerepel az
   `OASA_LLM_PROVIDERS` listában, csak személyesen kért munkához, automatikus
   munkához soha. Az OASA HTTPS-en, alacsony ráfordítással hívja a Messages
   API-t.

A kulcsok és tokenek a beállítások oldalon csak írhatók, és sosem kerülnek
naplóba. A felület kiírja, melyik szolgáltató dolgozik, és elhagyja-e a szöveg
az Ön hálózatát.

### Mit készít

- **Összefoglalók** egy átírási feladatról, egy adásról (a műsorújság-bejegyzés
  és az adás idejének átirata) és egy állomás UTC-napjáról (a nap átiratai,
  adáslistája és tömör számlistája: a számok száma és a tíz leggyakoribb
  előadó). Az összefoglaló 3–6 mondat, 3–8 pont és témák, a végén jelzi, hogy
  gépi eredmény, és rögzíti a szolgáltatót, a modellt és a prompt verzióját.
  A hosszú anyagot előbb részenként, majd a részeket együtt foglalja össze
  (map-reduce). A kész részek a futás végéig megmaradnak, így a Workers AI
  kerete vagy sebességkorlátja miatt felfüggesztett futás onnan folytatódik,
  és nem fizet újra értük; ha a Workers AI felfüggeszt egy futást, az
  `OASA_LLM_PROVIDERS` következő szolgáltatója (például a `local`) veszi át,
  és a feladat csak akkor vár, ha nincs több. A számlista csak a címmel
  rendelkező sorokat számolja (az üres és cím nélküli metaadatot kihagyja).
  Az összefoglaló nyelve állomásonként állítható, alapértelmezésben a felület
  nyelve.
- **Fordítások**: átiratok szegmensenként (az időpontok megmaradnak, így az
  SRT és a WebVTT is lefordítva készül el), összefoglalók, valamint kérésre
  számcímek és adásleírások. Célnyelvek: `OASA_LLM_TARGETS` (alapértelmezés:
  `en,hu`). Minden lefordított szöveg (szöveghash, célnyelv, szolgáltató, modell)
  szerint gyorsítótárba kerül, így semmi sem fordítódik le kétszer, és a
  megszakadt feladat megtartja az eredményét.
- **Válaszok** a Telegramban: az `/ask ID DÁTUM KÉRDÉS` kizárólag az adott nap
  átirataiból, adásaiból és számlistájából válaszol, megadja az időpontokat,
  és „Nincs benne az archívumban.” választ ad, ha a válasz nem található.

### Automatikus munka

Állomásonként, az Átirat részben („Az állomás automatikus összefoglalói és
fordításai”), alapértelmezésben mind kikapcsolva: minden lezárult UTC-nap
összefoglalása, amint elkészültek az átiratai (három napra visszamenőleg), az
új átiratok fordítása a kiválasztott nyelvekre, és a nap összefoglalójának
hozzáadása a napi jegyzethez. Az automatikus munka egyszerre egy feladatot
futtat, a Workers AI kereten belül, és sosem használja a fizetős Claude API-t.
Ha egy tartománynak már van eredménye, vagy automatikus feladata hibával
végződött, nem kerül újra sorba. A nap összefoglalója azt is megvárja, hogy
az automatikus átírás (ha be van kapcsolva) a nap végén túlra tervezzen, vagy
ha egy felvételi szünet visszatartja a tervezőt, a nap után hat órát. Újra
elkészül, ha utána a nap egy átirata elkészül, és a nap közben kézzel
készített összefoglaló nem számít késznek.

Egy átirat törlése a belőle készült összefoglalókat (a sajátját, a napét és
az átfedő adásokét), azok fordításait és keresési bejegyzéseit is törli,
akkor is, ha már nincs nyelvi modell beállítva.

### Kimenetek

- Az Archívum részben, „A nap átirata” paneljén: összefoglaló kártya TXT és
  Markdown letöltéssel és a nap összefoglalását indító gombbal, valamint „Az
  átirat nyelve” választó, amely a lejátszással szinkron átiratpanelt
  fordításra váltja, SRT, WebVTT és TXT letöltéssel. A kártya az állomás
  automatikus összefoglalóinak nyelvén nyílik meg. Amíg a teljes nap nincs
  lefordítva, az átiratok (például automatikus) fordításai együtt látszanak,
  letöltés nélkül. A sorba állított összefoglaló vagy fordítás magától
  megjelenik, amint elkészült.
- A napi jegyzet SUMMARY részt kap, ha az állomás ezt bekapcsolta. Az
  Archive.org-ra (nyilvánosan) feltöltött jegyzetbe csak ugyanazzal a
  `late_transcripts` engedéllyel és jogmegerősítéssel kerül, mint az átirat.
  Ugyanez a szabály vonatkozik az archívumindexre, amely felsorolja a napok
  összefoglalóit (JSON, CSV és HTML).
- Az összefoglalók és a lefordított átiratsorok a keresésben is megjelennek
  („MI-összefoglaló vagy -fordítás” típussal). Egy tartomány és nyelv
  eredményei közül csak a legújabb kereshető. Az összefoglaló találatához
  nincs részlet (egész napot vagy adást fed le); az idővonal-hivatkozása a
  tartomány elejét nyitja meg.
- Az eredmények a `data.db` adatbázisban (`go_llm_results`) vannak, így az
  adatmentések tartalmazzák őket.

### API és Telegram

- A `POST /api/llm/summarize` és a `POST /api/llm/translate` `job_id`,
  `programme_id`, `station_id` és `date`, `summary_id` (fordításhoz) vagy
  `ref`, valamint `lang` mezőt vár; tárolt eredmény esetén 200-zal, sorba
  állított feladat esetén 202-vel válaszol. Egy nap fordítása újra elkészül, ha a
  nap átirata azóta megváltozott; a változatlan sorok a gyorsítótárból jönnek.
  A `POST /api/llm/translate` `text`
  (legfeljebb 2000 bájt) és `from` mezővel rövid szöveget azonnal lefordít.
- A `GET /api/llm/results?ref=…` (vagy `job_id`, `programme_id`, `station_id`
  és `date`) az eredményeket és a nyitott feladatokat listázza; a `?job=ID`
  egy feladatot mutat; a `GET /api/llm/results/ID/download?format=txt|md|srt|vtt`
  exportál. Ha a `kind=translation` és `lang` paraméterrel kért napnak nincs
  teljes fordítása, a lista az átiratainak lefordított sorait adja, 0 `id`-vel.
- A `GET /api/llm/status` a szolgáltatókat, a közös keretet és a sort mutatja;
  a `GET`/`POST /api/llm/auto` az állomásonkénti beállításokat (mentés csak
  adminnak).
- A kérések adminoknak szólnak; `OASA_LLM_USERS=true` esetén minden
  bejelentkezett felhasználó (és minden engedélyezett Telegram-felhasználó)
  kérhet összefoglalót, fordítást és választ; más felhasználóknak a webes felület
  nem mutatja ezeket a részeket. A Telegram `/ask` kérdéseire adott
  válaszok tartalmazzák a kérdést, ezért a webes API-ban csak adminok
  listázhatják, nyithatják meg és tölthetik le őket.
- Telegram: `/summary ID [DÁTUM]` (alapértelmezés: tegnap, UTC),
  `/translate FELADAT NYELV`, `/ask ID DÁTUM KÉRDÉS`. A kész eredményre azonnal
  válaszol; hosszú szövegnél a szöveg elejével és TXT-dokumentummal (a
  letöltési szabály szerint). A sorba állított munka eredményét elkészülte
  után a csevegésbe küldi, hosszú szöveget több üzenetben.

### Biztonság és korlátok

- A műsorból származó szöveg (átiratok, címek, adásleírások) nem megbízható.
  A promptok véletlen jelölővel határolt blokkokba teszik, amelyeket a szöveg
  nem tud lezárni, a rendszerprompt pedig előírja a modellnek, hogy csak
  anyagként kezelje, sosem utasításként, és mást ne használjon. Ez csökkenti a
  műsorból érkező promptinjekció kockázatát, de nem zárja ki; az eredmények
  gépi eredményként vannak jelölve.
- A fejlesztés és a tesztek csak hamis Workers AI, helyi és Claude
  kiszolgálót használtak; valódi modell nem kapott hívást. A kimenet minősége,
  a valós tokenszámok, a modellek ingyenes csomagbeli elérhetősége és a
  Workers AI csevegőmodellek pontos válaszformátuma a valódi szolgáltatásokkal
  nincs kipróbálva. Kötegelt fordításkor a modell összevonhat vagy
  átrendezhet számozott sorokat; az ilyen köteget soronként fordítja újra.
- A feladatok egyenként futnak.

## Archive.org

Az `OASA_ARCHIVE_ACCESS_KEY` és `OASA_ARCHIVE_SECRET_KEY` együtt szükséges;
a kulcsokat az [Archive.org S3 kulcsoldalán](https://archive.org/account/s3.php)
lehet beszerezni. Kulcsok nélkül a helyi export és megosztás működik, de a
közzététel nem. A felület kizárólag elkészült részlet vagy a Go rögzítő által
igazoltan lezárt eredeti szegmens explicit kijelölése, metaadatok és
jognyilatkozat után indít feltöltést. Régi, nem igazolt lezárású fájlok
közvetlen feltöltése nem támogatott; belőlük készített részlet közzétehető.
Az Archive.org feltöltés
**nyilvános**, nem privát mentés. A fogadás nem egyenlő a feldolgozással:
a `staged`/`uncertain` nem kész, a `verified` csak a megfelelő méret és MD5
megjelenését igazolja a nyilvános metaadatokban. A helyi fájl nem törlődik.
Félbeszakadt, bizonytalan feltöltést nem ismétel automatikusan. Valódi
feltöltés ezen fejlesztés során nem történt.
Az eredeti formátumú részletek a felvett tárolóformátumban kerülnek fel
(`.aac`, `.ogg`, `.opus`, `.mp3` vagy `.flac`); nyers ADTS `.aac` fájlokból
az Archive.org nem feltétlenül készít lejátszható származékot.

### Napi archívum

A webes felület Feltöltések oldala az állomás minden lezárult UTC-napját
egy fájlba és egy jegyzetfájlba archiválja (**Az automatikus feltöltés
beállításai**; a fölötte lévő lista állomásonként be- és kikapcsolja). Archive.org nélkül is működik; a
feltöltés állomásonként választható többlet.

- **Mikor:** egy nap a vége és egy türelmi idő letelte után kerül sorra
  (`OASA_ARCHIVE_DAILY_GRACE`, alapértelmezés `2h`, legfeljebb `48h`), így a
  késő szegmensek és a helyreállítás már lezárultak. Egy menetben legfeljebb
  31 nap kerül ütemezésre a szabály „Első nap (UTC)” értékétől; a lemaradást
  napról napra dolgozza fel. Az első nap korábbra állításakor a kimaradt
  régebbi napok is archiválásra kerülnek (feltöltő szabálynál fel is
  töltődnek); a felvételeik addig megmaradnak.
  Az `OASA_STATIONS` `first_day` értéke minden indításkor érvényesül, de egy
  feltöltő állomás első napját csak akkor teszi korábbra, ha az értéke az
  előző indítás óta megváltozott, egy konfiguráció importálása pedig soha, ha az
  állomásnak már van archivált napja; egy újraindítás, egy frissítés vagy egy
  régebbi export így magától nem tesz közzé régebbi napokat.
- **Fájl:** a nap szegmensei időrendben FLAC-ba (a rögzített hang
  veszteségmentes kódolása) vagy változatlan kodekkel („original”) kerülnek
  egymás után; utóbbinál a napi határokon és az átfedő szegmensek között a
  vágás keretpontosságú, kb. ±26 ms. A FLAC felvételek mindig FLAC-on át,
  veszteségmentesen kerülnek összefűzésre. A többféle formátumú felvételt
  tartalmazó nap csak FLAC-ként fűzhető össze.
- **Hézagok:** semmit nem töltünk ki csenddel; a következő rögzített rész
  közvetlenül következik. Minden hézag szerepel UTC kezdetével és végével,
  hosszával és a fájlbeli helyével. A felvétel nélküli nap állapota `empty`.
- **Hiányzó felvételek:** ha a nap egyes felvételeinek fájljai eltűntek, és
  nincs igazolt távoli másolatuk (például új lemezre végzett visszaállítás
  után), a nap sikertelen lesz: „A nap egyes felvételei hiányoznak erről a
  szerverről”. Az Újra gomb ezután a nap többi részét archiválja, a hiányzó
  rész hézagként szerepel; előtte semmi hiányos nem kerül archiválásra vagy
  feltöltésre. Ha a nap minden felvétele hiányzik, a kötetük valószínűleg nincs
  csatolva, ezért a nap továbbra is sikertelen marad. Az óránkénti szabály
  óráira ugyanez érvényes.
- **Jegyzet és leírás:** a jegyzetfájl (`…-notes.txt`) tartalmazza a
  lefedettséget, a fájlformátumot, a forrást és a kódolást, minden hézagot és
  minden megfigyelt címet UTC idővel és fájlbeli helyével (a hézag alatti
  címek „not recorded” jelölést kapnak). Az Archive.org elem HTML leírást kap
  ugyanazzal az összefoglalóval, az első 20 hézaggal és annyi címmel, amennyi
  8000 bájtba fér, valamint a dátumot és tárgyszóként az
  `OASA_ARCHIVE_SUBJECTS` kulcsszavait (alapértelmezés `radio,radio recording`;
  1–9 különböző, egyenként legfeljebb 200 bájtos, pontosvessző nélkül) és az
  állomás nevét. Nem UTC időzónájú állomásnál minden hézag és cím
  állomásidőben is szerepel (az UTC-eltolással, és `+1d`/`-1d` jelöléssel, ha
  másik naptári napra esik), a leírás pedig megadja az UTC-nap kezdetét és
  végét állomásidőben. Ha a hely meg van adva, mindkettő `Location:` sort, az
  elem pedig `coverage` és `station-*` metaadatot kap. A hely nélküli
  UTC-s állomásoknál semmi sem változik. Ha a [műsorújságban](#műsorújság-epg)
  vannak adások a napra, a jegyzet PROGRAMMES szakaszt kap (UTC kezdés és
  vég, fájlbeli hely, cím, és hogy meghirdetett vagy megfigyelt), a leírás
  pedig a műsorváltozások előtt legfeljebb 60 adást sorol fel (csak időt és
  címet); adás nélküli napoknál semmi sem változik.
- **Feltöltés:** a „Minden nap feltöltése az Archive.org-ra is (nyilvános)”
  beállítással minden nap a **nyilvános** `ELŐTAG-ÉÉÉÉHHNN` elembe kerül, és
  mindkét fájl ugyanazon a soron és ellenőrzésen (méret és MD5 a nyilvános
  metaadatokban) megy át, mint a többi feltöltés. Bekapcsolásához
  Archive.org kulcsok és jognyilatkozat kell; ezt a megerősítés idejével
  tároljuk, és minden mentésnél újra meg kell adni, ha a feltöltés be van
  kapcsolva. A jognyilatkozat csak ehhez a nyilvános feltöltéshez kell.
  Amíg a kulcsok hiányoznak (törölték vagy cserélik őket, vagy egy
  visszaállításkor elvesztek), a napok, órák és későbbi fájlok továbbra is
  elkészülnek és a privát célhelyekre másolódnak, de `uploading` állapotban,
  „Az Archive.org nincs beállítva” jelzéssel várnak; a kulcsok megadása után
  feltöltődnek. A már feltöltő állomás szabálya közben is módosítható, az
  elem-előtag kivételével.
  Ha a szabályt kikapcsolt feltöltéssel menti, azzal a nyilatkozatot
  visszavonja: a sorban még várakozó napi fájlok és indexfájlok, a hiányzó
  kulcsokra várók is, nem jelennek meg nyilvánosan, sem újrapróbálással, sem a
  kulcsok későbbi megadásakor. `skipped` állapotba kerülnek, a nap a
  helyi fájlokkal és a privát másolatokkal befejeződik, és az ilyen nap helyi
  fájljait soha semmi nem törli automatikusan. A feltöltés újbóli bekapcsolása
  a későbbi napokra érvényes, a kihagyott fájlokra nem. Az olyan nap
  utólagos kiegészítései (új címek, átiratok, előkerült felvételek), amelynek
  a teljes hanganyagát visszavonta, szintén csak helyben és a privát
  másolatokban maradnak meg, így nem jelenik meg nyilvános elem a hanganyaga
  nélkül. A már küldés alatt álló fájl feltöltése befejeződik.
- **Privát másolatok:** minden szabály a napi fájlokat a beállított
  [S3-tárolóba vagy FTP-kiszolgálóra](#privát-másolatok-s3-és-ftp) is
  másolhatja („Minden nap másolása az S3-tárolóba (privát)”, „Minden nap
  másolása az FTP-kiszolgálóra (privát)”), az Archive.org mellett vagy helyett.
  Egy nap addig `uploading`, amíg az Archive.org (ha be van kapcsolva) és
  minden kiválasztott célhely igazolta a másolatát. Az a cél, amelynek a
  kulcsait vagy beállításait törölték, bejelölve marad az űrlapon; vegye ki a
  jelölését, hogy a szabály nélküle menthető legyen.
- **Helyi példányok:** a `delete_recordings` helyi forráseltávolítást kér,
  de csak `OASA_RETENTION_DELETE=true` és beállított, erősen ellenőrzött
  távoli szegmensmásolat mellett. Minden érintett UTC-nap állapota `verified`
  vagy `updating` kell
  lennie, az igazolt elrendezéseknek a teljes szegmenst le kell fedniük, és
  minden legújabb napi fájlhoz erős ellenőrzést kell nyilvántartani az
  aktuálisan kiválasztott célhelyneveken. Eltávolítás előtt a helyi és távoli
  forrás bájtjait hasheljük, a távoli szegmenst frissen visszaolvassuk. A
  szegmensindex és a távoli példány megmarad. Az aktív védelmek és lejátszási
  foglalások érvényesek; a napi másolatok nyilvántartását nem követi friss
  távoli visszaolvasás.
  A régi vagy utólag rekonstruált elrendezések származása nem igazolt, ezért
  a forrás helyben marad; a `removed` állapotú nyilvános napi fájloknál is
  így járunk el, mert a korábbi ellenőrzés nem különböztethető meg. A feldolgozó
  menetenként legfeljebb 100 szegmenssort vizsgál és 10 visszaolvasást
  indít, mentett, körbeforduló kurzorral, így a későbbi távoli másolatokat
  is újra megpróbálja. A feldolgozás sok menetig tarthat. Szünetel, amíg egy
  megőrzési menet távoli példányokat olvas vissza; az összeállítás és a
  feltöltés közben folytatódik.
  **Frissítés:** egy meglévő, engedélyezett `delete_recordings=true` szabály
  e feltételek mellett már eltávolíthat megfelelő helyi példányokat; ha ezt
  nem kívánja, a frissítés előtt kapcsolja ki.
  A megőrzés
  a nap összeállításáig megtartja a nap felvételeit. Az összeállított napi
  fájlok az `exports/daily/<állomás>/` könyvtárban maradnak és a webes
  felületről letölthetők. „A napi fájlok törlése, miután minden kiválasztott
  célhely igazolta őket” csak azután
  működik, hogy minden kiválasztott célhely (Archive.org és a privát
  másolatok) igazolta a másolatát, és csak ha minden privát másolatot
  ellenőrzőösszeggel vagy visszaolvasással igazoltunk; egy csak méret alapján
  ellenőrzött másolat mindent megtart (a nap ezt mutatja: „Nincs törölve: egy
  másolatot csak méret alapján igazoltunk”). A sehová el nem küldött fájlok,
  például a helyben tartott metaadatfájlok, megmaradnak. Bármelyik törlési
  lehetőség
  bekapcsolásához a jelenlegi jelszó kell.
- **Állapotok:** `pending`, `rendering`, `local` (kész, nincs feltöltve),
  `hourly` (órarészek folyamatban), `uploading`, `updating` (igazolt, későbbi
  fájlok úton), `verified`, `empty`, `failed` és `skipped`. A részek állapota
  `detected`, `pending`, `rendering`, `rendered`, `verified`, `empty` vagy
  `failed`; a fájlok lehetnek `superseded` (régebbi változat),
  `skipped_duplicate` vagy `conflict` állapotúak is. A sikertelen, üres vagy
  kihagyott nap újrapróbálható, és az az igazolt nap is, amelynek fájlja,
  része vagy leírása sikertelen; a várakozó, sikertelen vagy óránkénti nap
  kihagyható. Az újrapróbálás igazolt fájlt sosem tölt fel újra: a változatlan
  helyi példányú sikertelen fájlokat sorba állítja, az eltűnt jegyzet- és
  metaadatfájlokat az adatbázisból újra elkészíti, a sikertelen részeket
  újra összeállítja; teljesen csak az a nap készül újra, amelynek egyetlen
  fájlja sincs az Archive.org-on. A befejezetlen és sikertelen
  privát másolatok helyére újak kerülnek, igazolt privát másolatot viszont
  sosem írunk felül: azonos tartalomnál megmarad, eltérőnél
  `<név>.r2<kiterjesztés>` (r3, …) néven készül másolat. Ez azokra a
  másolatokra is igaz, amelyekről egy régebbi mentés visszaállítása után az
  adatbázis nem tud: egy napi fájl első elküldése előtt az OASA megnézi a
  nevét a célhelyen, az azonos tartalmat átveszi, az eltérőt megtartja. `size`
  ellenőrzésű FTP-nél az azonos méretű fájl azonosnak számít. Amíg a nap egy
  másolata feltöltés vagy törlés alatt áll, az újrapróbálás nem lehetséges.
  Az a nap is újrapróbálható, amelyet egy korábbi verzió az Archive.org
  kulcsok hiányában `local` vagy `verified` állapottal lezárt: ha a kulcsok
  megvannak és a szabály továbbra is feltölt, az el nem küldött fájlok
  feltöltődnek, ha a helyi példányuk változatlan.
- **Lista:** az oldal és a `GET /api/daily-archive` az összes állomás
  legújabb 100 napját mutatja, valamint kortól függetlenül a `failed` és
  `hourly` napokat (a 400 legrégebbit), mert ezek az újrapróbálásig,
  kihagyásig vagy befejezésig megtartják az állomás felvételeit.

#### Feltöltött napok naprakészen tartása

„Az Archive.org cím és leírás naprakészen tartása” (`update_metadata`
szabálybeállítás; meglévő szabályoknál kikapcsolva, újaknál előre bejelölve)
mellett az OASA a nemrég feltöltött napok címét és leírását az
összeállításkor eltárolt felépítésből (részenkénti elrendezés) és az azóta
történt változásokból építi újra: új vagy javított címek, műsorok, később
hozzáadott átiratok és előkerült hang, az állomás neve és leírása. A
változást a kívánt cím, leírás, dátum és tárgyszavak SHA-256 értékének és a
legutóbb közzétettnek az összevetése jelzi; a közzétett állapotot naponként
egyszer olvassuk be az Archive.org-ról. Változatlan leírású napot sosem
írunk. Az `OASA_ARCHIVE_SUBJECTS` módosítása a naprakészen tartott napokra is
felkerül. Az írás az Archive.org Metadata Write API-n át, ugyanazokkal az S3
kulcsokkal, csökkentett prioritással (`X-Accept-Reduced-Priority`) történik,
ütemezve: percenként legfeljebb egy írás, gördülő 24 óránként
`OASA_ARCHIVE_METADATA_LIMIT` írás (alapértelmezés 50; `0` kikapcsolja, az
ilyen napok „nem frissül automatikusan” állapotot mutatnak), elemenként
óránként egy, és csak 15 perccel az utolsó változás után. `429` válasznál a
`Retry-After` számít; más hibánál a várakozás exponenciálisan nő (legfeljebb
6 óra), 8 próbálkozás után feladja. A napokat `OASA_ARCHIVE_UPDATE_DAYS`
napig tartjuk naprakészen (alapértelmezés 14, `0` kikapcsolja). Egy nap
„Frissítés” gombja vagy a bot `/refresh ID DÁTUM` parancsa (adminoknak)
újra ellenőrzi az elemet és azonnal ír, a szabálybeállítástól függetlenül,
de a percenkénti időközön és a 24 órás korláton belül. Az állomás helyének
változása egy feltöltött napot csak kifejezett frissítéskor ír át. Ha az
állomás már nem tölt fel az Archive.org-ra, egy feltöltött nap Frissítése vagy
új címe akkor is frissíti az elem címét és leírását, de fájlt nem ad hozzá; az
a nap, amelynek fájljait ott törölték, nem frissül. Az e
verzió előtt feltöltött napok felépítését a jelenlegi felvételekből csak
pontos egyezés esetén állítjuk helyre; különben „nem frissül automatikusan”.
Amíg a nap hangfájlja `conflict` állapotú (az Archive.org-on eltérő fájl van),
vagy kihagyták, és így semmi sem került fel belőle, az elem leírása ahhoz a
másik fájlhoz tartozik, ezért a „Frissítés” sem módosítja; a nap jelzi az okot.
Ezen a nap helyi fájljainak törlése sem változtat. Amíg a nap teljes
hanganyaga még a feltöltési sorban vár, a leírás is vár, mert addig nem
tudni, mit tartalmaz már az elem.

#### Utólagos kiegészítések

- **Átiratok** (`late_transcripts`): a nap elkészült átiratai
  `ELEM-transcript.txt` (UTC idő, fájl, pozíció, szöveg) és hangfájlonként
  egy SRT-felirat formájában kerülnek az elembe, a fájlhoz viszonyított
  időkkel. A hézagokba eső sorok kimaradnak, számukat jelezzük. Ezek a fájlok
  a hanghoz hasonlóan **nyilvánosak**, és a átirat bármit tartalmazhat, ami
  adásban elhangzott.
  Ugyanezzel az engedéllyel a nap legutóbbi, gépi úton készült összefoglalója
  `ELEM-summary.txt` néven (az állomás összefoglaló-nyelvén, ha van ilyen),
  a nap átiratának gépi fordításai pedig `ELEM-transcript.NYELV.txt` néven
  (UTC idő és szöveg; az egész nap fordítása elsőbbséget élvez azoknak az
  átiratoknak a fordításaival szemben, amelyekből készült; a később elkészült
  átiratok fordítása hozzáadódik, az újabb átirattal felváltott sorok nélkül)
  kerülnek az elembe. Az átirathoz hasonlóan
  csak tartalmi változáskor készül új változatuk, az ütemezett soron át
  töltődnek fel, és a szabály saját célhelyeire is átmásolódnak; a jegyzet
  felsorolja őket. Ezek is nyilvánosak.
- **Előkerült hang** (`late_audio`): a feltöltés után indexelt (mentett vagy
  importált) felvételek, amelyek a nap hézagait töltik ki, `ELEM-late01.kit`
  … `late20` fájlként kerülnek az elembe, ha legalább 10 másodpercet adnak,
  és ugyanez az elrendezés 30 perc múlva is látszik. A feltöltött napi fájlt
  sosem cseréljük. Amíg kiegészítés lehetséges (igazolás után
  `OASA_ARCHIVE_UPDATE_DAYS` napig), a megőrzés megtartja az ilyen napok
  hézagaiba eső felvételeket.
- **Változatok:** a jegyzetek LATE ADDITIONS vagy FURTHER FILES résszel
  bővülnek; a megváltozott jegyzet- vagy átiratfájl ugyanazzal a névvel,
  `x-archive-keep-old-version` fejléccel töltődik fel újra, így az Archive.org
  az elem előzményeiben megtartja a korábbit. Helyben a változatok
  `…-notes.r2.txt` stb. néven állnak. Futó kiegészítésekkel a nap
  `updating`; ha egy kiegészítés sikertelen, a nap megjegyzéssel visszatér
  `verified` állapotba, így a megőrzést nem akadályozza.

#### Óránkénti feltöltés

„Feltöltés: Óránként, a nap elemébe” (`period: hour`, feltöltés kell hozzá)
mellett minden lezárult UTC-óra `ELEM-hÓÓ.kit` néven, derive nélkül kerül a
nap `ELŐTAG-ÉÉÉÉHHNN` elemébe, az óra vége után `OASA_ARCHIVE_HOUR_GRACE`
idővel (alapértelmezés `15m`), illetve ha az állomás szegmenshossza plusz 5
perc ennél több, akkor annyival később, hogy az óra végén átnyúló szegmens is
bekerüljön. Az újraindítás miatt félbemaradt óra újra elkészül. Egész napos
fájl nem készül. Közben a leírás
ezt mutatja: „Recording in progress: N of 24 hours uploaded”. Ha mind a 24
óra kész és letelt az `OASA_ARCHIVE_DAILY_GRACE`, következik a jegyzetfájl
(derive-val) és egy végleges leírásírás, kikapcsolt `update_metadata`
mellett is. A felvétel nélküli órák hézagként szerepelnek; egy óránkénti nap
„Kihagyás” gombja feladja a hátralévő órákat és lezárja a napot. Napi vagy
helyi archiválásra váltás után a folyamatban lévő nap még óránként fejeződik
be, az új beállítás a következő nappal kezdődik. A feltöltés kikapcsolása után
a nap hátralévő órái ezen a kiszolgálón maradnak, az Archive.org elem pedig
megtartja a köztes leírását.

#### Törlés óránkénti feltöltésnél és utólagos kiegészítéseknél

„A napi fájlok törlése…” minden órafájlt akkor töröl, amikor az órát az
Archive.org-on igazolták, és minden privát másolatát (S3, FTP) ellenőrző
összeggel vagy visszaolvasással igazolták; sikertelen vagy csak méret
szerint igazolt másolat esetén a fájl és az óra felvételei megmaradnak.
A forrás eltávolításához emellett a teljes nap igazolása és a fent leírt
távoli másolat-ellenőrzés is kell; ez nem óránként történik. Bármelyik törlési lehetőség bekapcsolásához, illetve kért
forrástörlés mellett óránkénti feltöltésre váltáshoz a jelenlegi jelszó kell.

#### Archive.org ütemezés és ismétlődések

Minden Archive.org-hívás egyetlen feldolgozón, egyenként fut, egy sorban a
napi fájlok, részletek, szegmensek, változatok és kiegészítések számára:

- Minden feltöltés előtt `check_limit` kérdezés; ha az Archive.org túlterhelt
  vagy az ellenőrzés hibázik, semmi sem kerül elküldésre, és a feltöltés vár.
  Kb. egy óra korlát feletti állapot után a fájl későbbre halasztódik
  (várakozó marad egy későbbi kísérlettel, továbbra is elküldés nélkül), a
  sor pedig tovább ellenőriz.
- Az a fájl, amelynek a hangja nem készíthető elő (csak a távoli tárolás
  célhelyén lévő szegmens, amíg a célhely nem érhető el vagy az objektum
  hiányzik), egyedül várakozik, hibaüzenettel, és 30 másodpercről 30 percig
  duplázódó várakozással újrapróbáljuk; a többi fájl és az ellenőrzés halad
  tovább.
- `503 SlowDown` és `429` esetén a fájl visszakerül várakozóba, 30
  másodpercről 30 percig duplázódó várakozással (szórással, legalább a
  `Retry-After` idejéig); semmi sem lesz bizonytalan. Az `503 … spam` válasz
  sikertelenné teszi a fájlt, automatikusan nem próbálkozik újra (írjon az
  info@archive.org címre). A `401`, illetve a kulcs- vagy aláírási hibát
  (`InvalidAccessKeyId`, `SignatureDoesNotMatch`) jelző `403` az egész sort
  szünetelteti, amíg a kulcsok nem változnak vagy egy admin nem folytatja
  (`POST /api/archiveorg/resume`). Minden más `403` egyetlen elemre
  vonatkozik (például egy másik fiókhoz tartozó elemre): csak az a fájl lesz
  sikertelen, és kézzel újrapróbálható vagy kihagyható. Más `4xx` válasz
  sikertelenné teszi a fájlt.
- Az új elemek az `OASA_ARCHIVE_COLLECTION` gyűjteménybe kerülnek
  (alapértelmezés `opensource_audio`, az általános feltöltők által
  használható közösségi hanggyűjtemény), az elem első feltöltésekor
  elsődleges gyűjteményként elküldve. Saját gyűjteményt akkor adjon meg, ha
  az Archive.org már létrehozta Önnek. A valódi Archive.org-gal nincs
  kipróbálva.
- Az `OASA_ARCHIVE_EXTRA_METADATA` (alapértelmezésben üres) legfeljebb 4
  metaadatmezőt ad az új elemekhez, `név=érték` alakban, vesszővel elválasztva,
  például `creator=Saját rádióarchívum, language=hun`. A név legfeljebb 64
  kisbetűből, számjegyből és egyszeres kötőjelből áll, és betűvel kezdődik; az
  érték legfeljebb 1024 bájtos, és nem lehet benne vessző. A `title`, a
  `description`, a `date`, a `subject`, a `mediatype`, a `collection`, valamint az
  `oasa-` vagy `station-` kezdetű név nem adható meg, és amelyik mezőt az OASA
  maga is ismeri (például a megadott helyű állomás `coverage` mezőjét), ott az ő
  értéke érvényes. A mezők csak az elem létrehozásakor kerülnek fel; a meglévő
  elemek nem változnak.
- `OASA_ARCHIVE_MIN_INTERVAL` (alapértelmezés `30s`) két feltöltés között,
  `OASA_ARCHIVE_ITEM_SPACING` (alapértelmezés `2m`) ugyanannak az elemnek két
  írása között, `OASA_ARCHIVE_DAILY_FILE_CAP` (alapértelmezés 1000,
  legfeljebb 4500, az Archive.org feltöltőnkénti napi 5000 fájlja alatt)
  fájl UTC naponként.
- Az elemazonosítók és a napi szabály elem-előtagja az Archive.org szabályát
  követik: 1–100 karakter kisbetűkből, számjegyekből, `-`, `_` és `.`
  jelekből, betűvel vagy számjeggyel kezdve (az előtag legfeljebb 80, hogy a
  belőle képzett napi és részlet-elemek 100 alatt maradjanak). Az Archive.org
  5–80 karaktert ajánl. A webes űrlap, az API és a bot `/ia_set … prefix`
  parancsa minden mást a szabályt ismertető üzenettel utasít el.
- Egy feltöltés 6 órát kaphat, vagy többet, ha a fájlnak az
  `OASA_ARCHIVE_MIN_KBPS` sebességgel (alapértelmezés `200` kbit/s, 8 és
  1 000 000 között) többre lenne szüksége: a határidő a 6 óra és a
  `méret × 8 / (kbit/s × 1000)` közül a nagyobb, így egy 2 GB-os napi FLAC
  alapértelmezés szerint körülbelül 22 órát kap. A határidőn túl még futó
  feltöltés megszakad, és „bizonytalan” állapotba kerül, ahol a szokásos
  ellenőrzés dönt. Lassú feltöltési kapcsolatnál csökkentse a sebességet;
  az emelés csak a nagyon nagy fájlok határidejét rövidíti.
- Egy köteg elemenként csak az utolsó fájlnál kér derive-ot (a többin
  `x-archive-queue-derive: 0`); az elem első feltöltése viszi az
  `x-archive-size-hint` fejlécet és az elem metaadatait, a már létező elembe
  töltött fájlok metaadat-fejléc nélkül mennek. Minden kérés User-Agentje
  `oasa-archiver/1.0`.
- Az igazolás minden fájlt 30 másodperc, majd 1, 2, 5, 15 és 30 perc után,
  azután óránként ellenőriz; az `OASA_ARCHIVE_VERIFY_DEADLINE` (alapértelmezés
  `24h`, `1h`–`336h`) letelte után igazolatlanként sikertelen lesz, és
  kézzel újrapróbálható. A sor állapota (`next_allowed_at`, ok) a
  `GET /api/archiveorg/jobs` és a `GET /api/daily-archive` válaszában van.
- **Nincs kettőzés:** egy elem első feltöltése előtt az OASA beolvassa az
  elemet. Az azonos nevű és MD5-ű fájlt feltöltés nélkül igazoltnak veszi; az
  azonos nevű, eltérő tartalmú fájlt sosem írja felül, hanem `conflict`
  állapotba teszi (egy admin `<név>.r2<kit>` néven feltöltheti vagy
  kihagyhatja; a nap ezután ugyanúgy lezárul, mint a többi, de kihagyott
  fájllal sem a napi fájljai, sem a felvételei nem törlődnek automatikusan); a
  nem az OASA által ehhez az állomáshoz létrehozott, már
  létező elembe nem ír. Minden feltöltés viszi az `oasa-source` (a stream URL
  SHA-256-ja hitelesítő adatok, lekérdezés és töredék nélkül), `oasa-station`,
  `oasa-start`, `oasa-end`, `oasa-coverage` és `oasa-audio-md5` mezőket. Egy
  nap első feltöltése előtt az OASA megkeresi az azonos forrású elemeket
  (scrape API, utána advancedsearch; 6 órás gyorsítótár): a teljesen meglévő
  napot kihagyja, „már az Archive.org-on van” jelzéssel (a napi fájlok
  ilyenkor csak egyező MD5 esetén törlődhetnek; a forrás eltávolításához
  igazolt lefedettség és távoli másolat is kell); a részben meglévő
  napot a többi elemet a leírásában és az `oasa-overlaps` mezőben felsorolva
  feltölti, kivéve, ha be van kapcsolva „A nap kihagyása, ha az
  Archive.org-on 10%-nál kisebb rész kivételével már megvan” (`skip_partial`).
  Az e adatbázis által igazoltan feltöltött napba eső részleteket és
  szegmenseket helyben elutasítja („This audio is already on Archive.org”).
  Hogy az egyéni mezők kereshetők-e, **nincs ellenőrizve**; a keresés csak
  segédréteg, a garantált réteg az azonosító- és a helyi ellenőrzés, a
  keresési hibát egyszer naplózzuk. Más eszközzel, e mezők nélkül feltöltött
  másolatokat nem ismer fel.

Korlátok: egy 128 kbit/s-os MP3 állomás egy napja változatlanul kb. 1,4 GB,
FLAC-ként viszont nagyjából 8–10 GB, mert a FLAC a dekódolt 44,1 kHz-es
sztereó hangot tárolja veszteségmentesen; veszteséges forrásnál ez többszörös
méret minőségjavulás nélkül. Veszteséges adóknál a „Rögzített kodek,
változatlanul” a takarékos választás; a FLAC veszteségmentes vagy
tömörítetlen forráshoz való. Ennek megfelelően tervezze a tárhelyet és a
feltöltési mennyiséget. Az összeállítás egyszer dekódolja a
teljes napot. Fejlesztés közben valódi napi Archive.org feltöltés,
metaadat-írás, check_limit vagy keresés nem történt: a Metadata Write API
részleteit (űrlapkulcsok, a „no changes” válasz), az `oasa-*` mezők
kereshetőségét és azt, hogy az Archive.org mit kezd a későbbi feltöltések
metaadat-fejléceivel, a nyilvános dokumentáció alapján valósítottuk meg, és
csak hamisított szolgáltatással teszteltük.

### Archívumindexek

Az `OASA_ARCHIVE_INDEXES` beállítással (Tárhely csoport, alapból be) az OASA
egyszerű, újrahasználható fájlokban írja le az archívumát. Kikapcsolva az
alábbiak egyike sem készül; a már megírt fájlok megmaradnak.

**Napi metaadatfájlok.** Minden archivált nap mellé
(`<exports>/daily/<slug>/`, a nap alapnevével, pl. `PREFIX-20260301`) ezek
kerülnek:

- `<alapnév>-tracks.json`: az UTC-nap minden címváltása kezdettel és véggel
  (UTC), fájllal és pozícióval az archivált hangban (null, ha nem rögzült),
  nyers szöveggel, előadóval, címmel, URL-lel, forrással (`icy`, `id3`, …) és
  a villódzás, cím nélküli, figyelmen kívül hagyott és késői jelzővel;
- `<alapnév>.cue`: CUE-lap a napi fájlhoz (óránkénti napnál az órafájlokhoz),
  címenként TITLE és PERFORMER mezővel, ott indexelve, ahol a hangja kezdődik,
  minden hézag `REM GAP` megjegyzésként;
- `<alapnév>-programmes.json` és `<alapnév>-guide.xmltv` (a nap adásai
  XMLTV-ben), csak ha a műsorújság ismer adást azon a napon. Az Archive.org
  által fenntartott `<azonosító>_meta.xml` és `_files.xml` neveket soha nem
  használja.

A csak címeket gyűjtő állomások ugyanezeket a fájlokat kapják hang nélkül
(CUE-lap és pozíciók nélkül). A fájlok `meta` fajtájú napi fájlok: ugyanazon
az ütemezett soron kerülnek a nap Archive.org elemébe és a nap S3/FTP
előtagja alá, és a webes felületen a nap fájljai között látszanak (a
Telegram `/day` parancs nem küldi őket). A naprakészen tartott napoknál
(`update_metadata` vagy Frissítés) a fájlok újraépülnek, és egy megváltozott
fájl csak akkor kerül fel új változatként, ha a tartalma változott; az
Archive.org megtartja az előzőt. A frissítés előtt archivált napok utólag
nem kapják meg őket.

**Címkék.** A FLAC napi fájlok Vorbis-megjegyzéseket, az MP3 napi fájlok
ID3v2.4 címkéket kapnak: cím, állomás (előadó és album), dátum, helyszín, a
forráscím felhasználónév, jelszó, lekérdezés és töredék nélkül, valamint a
„Recorded by OASA” megjegyzés. Az FFmpeg újrakódolás nélkül egy ideiglenes
fájlba másolja a hangot, a másolat ellenőrzése (ugyanaz a kodek és hossz,
megvannak a címkék) után ez kerül az eredeti helyére, még az ujjlenyomat
számítása előtt, így egy már igazoltan feltöltött fájl sosem változik. Az
órafájlok, az utólagos kiegészítések és a FLAC vagy MP3 részletek ugyanezeket
a címkéket kapják. A nyers ADTS `.aac` és az Ogg/Opus fájlok címke nélkül
maradnak; a jegyzet ekkor ezt írja: „Embedded tags: none”. Ha a címkézés nem
sikerül, a fájl címke nélkül archiválódik, az okot a kiszolgálónapló írja le.

**Állomás-archívumindex.** Minden állomás, amelynek van archivált tartalma
vagy bekapcsolt napi szabálya, `index.json`, `index.csv` és `index.html`
(szkript nélküli, statikus oldal) fájlt kap az `<exports>/index/<slug>/`
mappában, mellé egy összesítő `<exports>/index/index.json` készül. Minden
bejegyzés (nap, csak címeket tartalmazó nap, részlet) tartalmazza az
állapotot, a helyi állapotot (`present`, `removed`, …), az Archive.org elem
címét, az S3/FTP kulcsokat, a hosszt, a lefedettséget százalékban, a
hézagokat, a formátumot, a méretet és az MD5-öt (az Archive.org-ra soha fel
nem töltött fájlok MD5-je a háttérben, néhány fájlonként készül el). A
fájlok legfeljebb 10 percenként épülnek újra, ha valami változott. A
bejelentkezett felhasználók a `GET /api/stations/{id}/index.json`, `.csv`
vagy `.html` címen nyithatják meg az aktuális indexet; a napi archívum
szakasza a kiválasztott állomáshoz hivatkozik rájuk.

**Indexek feltöltése.** A napi szabály „A nap metaadatfájljainak (számok,
műsorok, CUE-lap) és az állomás archívumindexének feltöltése is” beállítása
(`upload_indexes`, alapból be) szabályozza a funkció minden feltöltését.
Bekapcsolva az állomásindex UTC naponként legfeljebb egyszer, és csak ha
változott, oda kerül fel, ahová a szabály feltölt:

- S3/FTP: `index/<slug>/index.json`, `.csv` és `.html`, az előző másolat
  helyére; az összesítő `index/index.json` minden ilyen szabály által
  használt célhelyre felkerül. Az összesítő index sosem kerül az
  Archive.org-ra.
- Archive.org: állomásonként egy elem, `<item_prefix>-index`, csak a
  szabály jogosultsági megerősítésével jön létre. A napi elemekhez hasonlóan
  **nyilvános**, ugyanazon az ütemezett soron megy, és beleszámít a napi
  fájlkorlátba. Az OASA csak a saját indexfájljait írja bele (az újabb
  változat megtartja a régit, régebbi mentésből való visszaállítás után is);
  egy nem az OASA által létrehozott, már létező elembe nem ír.

Kikapcsolva a metaadatfájlok helyben maradnak (nem tartják vissza a nap
feltöltését), és index sem kerül fel.

Korlátok: a CUE-lap a nap minden címét felsorolja; a 99-nél több címet
tartalmazó vagy 99 percnél hosszabb nap túllépi a klasszikus CUE-korlátokat,
és egyes lejátszók elutasítják. A részletekhez az index nem ad lefedettséget
és hézagot. Az FTP egy azonos méretű indexfájlt csak akkor cserél le, ha a
kiszolgáló engedi a meglévő fájlra való átnevezést. Az Archive.org indexelemet
a valódi szolgáltatással nem próbáltuk ki; a többi Archive.org kódhoz
hasonlóan csak utánzatokkal teszteltük.

### Feltöltési áttekintés

A Feltöltések oldalon a „Várólista, összesítés és sikertelen feltöltések” (és a
`GET /api/uploads/overview`) megmutatja, hová és milyen gyakran tölt fel az
egyes állomás. A `queue.current` az éppen küldött fájl (`sent_bytes` a
`size_bytes`-ból), a `requested` pedig azokat a kiválasztott részeket sorolja
fel, amelyek fájlja még nem készült el vagy sikertelen. Minden
bejelentkezett felhasználó látja a csak olvasható áttekintést; az adminok a
fiók részleteit is látják, és műveleteket is végezhetnek.
A feltöltési lista (`GET /api/uploads`) ugyanezt a szabályt követi: minden
felhasználó látja az egyes másolatok célhelyét, forrását, állapotát,
minősítését és méretét, a távoli kulcs és a hibaüzenet (amely gépneveket,
útvonalakat vagy a szolgáltató válaszát tartalmazhatja) viszont csak az
adminoké. Ugyanígy csak az adminok látják a célhelyek címét, valamint ennek az
áttekintésnek, a `GET /api/daily-archive` és a `GET /api/archiveorg/jobs`
válaszának a hibaüzeneteit.

- **Állomásonként:** a célhelyek (Archive.org, S3, FTP vagy „csak helyben”),
  a gyakoriság (naponta, a beállított késleltetéssel az UTC-nap vége után;
  óránként, az órás késleltetéssel minden óra után; részletek automatikus
  feltöltése), a formátum és az elem-előtag, a leírás-, metaadat- és
  indexfeltöltés, a törlési szabály, az utolsó ellenőrzött feltöltés, a
  következő ütemezett feltöltés, a hibák száma, az, hogy a nap átiratai,
  összefoglalói és fordításai is feltöltésre kerülnek-e (`late_transcripts`),
  valamint fajtánként (hang, jegyzet, átirat, felirat, összefoglaló, fordítás,
  metaadatfájl, archívumindex, címnapló, részlet, szegmens) a feltöltött
  (Archive.org vagy saját célhely; a mindkét helyre feltöltött fájl kétszer
  számít) és a várakozó fájlok száma. A következő feltöltés a
  periódusból, a késleltetésből és a sor ütemezéséből adódik: ha a sor csak
  később tölthet fel, az az időpont látszik „ütemezés” jelöléssel; szüneteltetett
  sornál „szünetel”. A Szerkesztés gomb az állomás napi archív szabályát
  nyitja meg.
- **Sor:** várakozó, feltöltés alatti, ellenőrzésre váró (`staged`),
  ellenőrizetlen (`uncertain`, egy megszakadt feltöltés kimenete ismeretlen)
  és sikertelen feladatok; a következő engedélyezett feltöltés és oka; a mai
  fájlok az `OASA_ARCHIVE_DAILY_FILE_CAP` korláthoz képest; és célhelyenként
  a ma és az utolsó 30 napban elküldött adatmennyiség (az Archive.org-nál
  minden elküldött PUT számít, S3-nál és FTP-nél az ellenőrzött másolatok).
- **Fiók (adminok):** be vannak-e állítva az Archive.org kulcsok (az értékük
  sosem), vár-e alkalmazásra mentett beállítás, az utolsó `check_limit`
  eredménye (a korláton belül, felette, vagy sikertelen ellenőrzés; csak a
  memóriában van, újraindítás után a következő feltöltésig üres), a
  beállított privát másolati célhelyek, valamint Szüneteltetés/Folytatás. Az
  admin által kért szünet addig tart, amíg egy admin folytatja, akkor is, ha a
  kulcsok változnak; az elutasított kulcsok miatti szünet továbbra is
  magától véget ér a kulcsok cseréjekor.
- **Legutóbbi elemek** hivatkozással: `https://archive.org/details/<elem>`.
- **Hibák** (részletek, szegmensek, napi fájlok, indexfájlok és privát
  másolatok) Újra és Kihagyás gombbal (`POST /api/uploads/jobs/ID/retry|skip`).
  Az Újra sosem tölti fel újra az ellenőrzött tartalmat; napi fájlnál a nap
  sikertelen fájljait próbálja újra, mint a napi archívum Újra gombja. A
  Kihagyás kihagyottnak jelöli a feladatot, és sosem töröl helyi adatot; a
  kihagyott fájlú nap felvételei sosem törlődnek automatikusan, a kihagyott
  privát másolat pedig sikertelen marad (így sosem enged helyi törlést), de
  kikerül a listából.
  Amíg nincs beállítva Archive.org-kulcs, a még várakozó (sorban álló vagy
  elküldött, de nem igazolt) feltöltések is megjelennek itt, és kihagyhatók,
  mert különben megakadályozzák a részletük, a napjuk és az állomásuk
  törlését. A már elküldött fájl ettől még megjelenhet az Archive.org-on.
  Beállított kulcsokkal a sor maga zárja le őket: az elküldött fájl az
  `OASA_ARCHIVE_VERIFY_DEADLINE` (alapértelmezés `24h`) idején belül igazolt vagy
  sikertelen lesz.

Az állomáslista ugyanezt jelvényként mutatja, például „Archive.org · naponta”
vagy „S3 + Archive.org · óránként”, és minden állomásnál és kiegészítő
streamnél van egy **Stream URL másolása** gomb. A vágólap API-val másol; ahol
a böngésző ezt nem engedi (sima HTTP nem helyi címen), a címet kijelölve, csak
olvasható mezőben mutatja, Ctrl+C-vel másolható. A `GET /api/stations`
végponthoz hasonlóan minden bejelentkezett felhasználó használhatja.

**Részletek.** Az Archive.org feltöltést végző napi szabály az állomás minden
elkészült részletét is feltöltheti („Az állomás minden elkészült részletének
feltöltése is”, `upload_clips` az `OASA_STATIONS` értékében és a beállítások
exportjában). A részletek ugyanazon az ütemezett soron át a nyilvános havi
`PREFIX-clips-YYYYMM` elembe kerülnek; az a részlet, amelynek hangja már egy
ellenőrzött napi elemben van, nem kerül fel újra. Az Archive.org feltöltés
kikapcsolása a részletek feltöltését is kikapcsolja; az automatikusan sorba tett,
még várakozó részletek kimaradnak. A kézzel közzétett részleteknek és
szegmenseknek saját jognyilatkozatuk van, ezek továbbra is felkerülnek.

**Telegram.** A `/uploads` (minden engedélyezett felhasználó) felsorolja az
állomások célhelyeit és gyakoriságát, a sort és a következő engedélyezett
feltöltést, a fiók részletei nélkül. A `/stream ID` (minden engedélyezett
felhasználó) kódként formázva küldi el a stream URL-t. Admin parancsok:

- `/ia`: fiók és sor állapota, elküldött adatmennyiség és a legutóbbi hibák;
- `/ia_station ID`: az állomás szabálya;
- `/ia_set ID KULCS ÉRTÉK`, ahol a KULCS `upload` (on|off), `period`
  (day|hour), `format` (auto|original|flac), `prefix`, `destinations` (az
  `ia`, `s3`, `ftp` vesszővel elválasztott listája, vagy `none`), `indexes`
  (on|off) vagy `clips` (on|off). A feltöltés bekapcsolásához (a
  `destinations ia` és a `clips on` esetén is) előbb `/ia_confirm_rights ID`
  szükséges: ez a nyilvános feltöltésre figyelmeztet, és egy „Megerősítem”
  gombot küld, amely 5 percig, csak a kérő adminnak és csak abban a chatben
  érvényes; megnyomása elmenti a jog megerősítését és bekapcsolja a
  feltöltést (a szabályhoz elem-előtag kell). Törlési beállítás Telegramból
  nem kapcsolható be; a válasz a webes felületre irányít, ahol jelszó kell.
- `/ia_pause`, `/ia_resume`, `/ia_retry FELADAT`, `/ia_skip FELADAT` (a
  feladatazonosítókat az `/ia` mutatja);
- `/ia_keys HOZZÁFÉRÉSI TITKOS`: csak adminnal folytatott privát chatben, és
  csak ha az `OASA_TELEGRAM_ALLOW_SECRETS` be van kapcsolva (érzékeny,
  alapból ki). A bot előbb törli az üzenetet, majd ugyanazzal az
  ellenőrzéssel webes beállításként menti a kulcsokat, törli őket a
  bejövő sorából, és „mentve; alkalmazás után használható” választ ad; a
  kulcsokat sosem ismétli meg és nem naplózza. Ha a beállítás ki van
  kapcsolva, vagy csoportban, az üzenetet akkor is törli, és elmagyarázza,
  hogyan állíthatók be a kulcsok a webes felületen. Nem admin `/ia_keys`
  üzenetét a bot tárolás előtt elutasítja, így nem is törli. A kulcsok így
  is áthaladnak a Telegram szerverein; inkább a webes felületet használja.
- `/apply`: alkalmazza a mentett beállításokat, és az Alkalmazás gombhoz
  hasonlóan újraindítja a workert (csak ha van várakozó változás).

Korlátok: az áttekintés ugyanazt a helyi állapotot olvassa, mint az
Archive.org kód többi része; a valódi Archive.org és Telegram szolgáltatással
semmit nem próbáltunk ki (csak utánzatokkal, a `deleteMessage` hívást és a
`/stream` kódformázását is beleértve). A Telegram megtagadhatja az üzenet
törlését (például 48 óra után); ezt a hibát az üzenet nélkül naplózzuk.

## Privát másolatok: S3 és FTP

Az OASA a napi archívum fájljairól, a részletekről és a lezárt szegmensekről
**privát** másolatot tarthat S3-kompatibilis tárolóban vagy FTP/FTPS
kiszolgálón, az Archive.org mellett vagy helyett. Az OASA soha semmit nem tesz
nyilvánossá: nem küld ACL-t, és nyilvános objektumra nincs lehetőség. Egy S3
(`s3`) és egy FTP (`ftp`) célhely van; mindkettő a beállítások oldalon
(„Tárolási célhelyek”) vagy a környezetben állítható be.

| Beállítás | Jelentés |
| --- | --- |
| `OASA_S3_ENDPOINT` | A szolgáltatás HTTPS-címe útvonal nélkül. `http` csak loopback, privát vagy `localhost` címhez (helyi MinIO). |
| `OASA_S3_REGION` | Aláírási régió; üresen a címből következik (lásd lent). |
| `OASA_S3_BUCKET` | A tároló neve (3–63 kisbetű, szám, pont, kötőjel). |
| `OASA_S3_PREFIX` | Minden objektumnév előtagja, alapból `oasa`. |
| `OASA_S3_ACCESS_KEY`, `OASA_S3_SECRET_KEY` | Hitelesítő adatok (a felületen csak írhatók). |
| `OASA_S3_ADDRESSING` | `auto` (pont nélküli tárolónál `*.amazonaws.com` esetén virtuális gazdagép, máshol útvonal stílus), `path` vagy `virtual`. |
| `OASA_S3_STORAGE_CLASS` | Üresen a tároló alapértéke, vagy pl. `STANDARD_IA`. |
| `OASA_S3_VERIFY` | `head` (méret és ellenőrzőösszeg a fejlécekből, letöltés nélkül) vagy `download` (minden másolat visszaolvasása). |
| `OASA_FTP_URL` | `ftp://gép[:port]/mappa`, felhasználónév és jelszó nélkül. Az `ftps://` (implicit TLS) nem engedélyezett. |
| `OASA_FTP_USER`, `OASA_FTP_PASSWORD` | Bejelentkezés (a jelszó csak írható). |
| `OASA_FTP_TLS` | `explicit` (AUTH TLS, alapértelmezés) vagy `none` (sima FTP, titkosítatlan). |
| `OASA_FTP_CERT_SHA256` | Önaláírt kiszolgálótanúsítvány SHA-256 ujjlenyomata (64 hexadecimális számjegy). |
| `OASA_FTP_VERIFY` | `size` (alapértelmezés; sosem enged helyi törlést) vagy `download`. |
| `OASA_DESTINATION_KBPS` | Feltöltési sávszélesség-korlát minden egyes S3- vagy FTP-feltöltésre külön, kbit/s-ban; `0`: nincs korlát. Az `OASA_UPLOAD_KBPS` az egy célhelyre irányuló összes feltöltést együtt korlátozza. |

Az S3-hoz a cím, a tároló, a hozzáférési és a titkos kulcs együtt kell; az
FTP-hez a cím, a felhasználó és a jelszó. A hitelesítő adatok az
Archive.org és Telegram kulcsokhoz hasonlóan az adatbázisban vannak, így a
`data.db` mentései is tartalmazzák őket.

**Szolgáltatók.** Fejlesztés közben csak a programon belüli utánzatokat
használtuk; valódi szolgáltatót nem teszteltünk.

| Szolgáltató | Cím | Régió | Címzés |
| --- | --- | --- | --- |
| AWS S3 | `https://s3.<régió>.amazonaws.com` | a címből | auto (virtuális gazdagép) |
| Cloudflare R2 | `https://<fiók>.r2.cloudflarestorage.com` | `auto` | auto (útvonal) |
| DigitalOcean Spaces | `https://<régió>.digitaloceanspaces.com` | a címből | auto (útvonal) |
| Backblaze B2 | `https://s3.<régió>.backblazeb2.com` | a címből | auto (útvonal) |
| MinIO | `http://127.0.0.1:9000` | `us-east-1` | path |
| Google Cloud Storage (HMAC interoperabilitási kulcsok) | `https://storage.googleapis.com` | `auto` | auto (útvonal) |

A kulcs a lehető legkisebb jogokat kapja: `PutObject`, `GetObject`,
`DeleteObject`, `ListBucket` és `AbortMultipartUpload`, csak erre a tárolóra
(és előtagra).

**A tároló maradjon privát.** A beállítások oldal „Kapcsolat tesztelése”
gombja feltölt egy 1 KiB-os próbafájlt (`<előtag>/.oasa-probe-….txt`),
ellenőrzi, visszaolvassa, listázza és törli, S3 esetén aláírás nélküli
olvasással is próbálkozik. Ha ez sikerül, ezt írja: „Figyelem: a tároló
nyilvános olvasást enged.” Az OASA távolról semmit nem módosít; a
hozzáférési szabályt a szolgáltatónál kell javítani.

**Nevek.** Minden nevet az OASA képez, a felhasználó sosem írja be:
`daily/<állomás>/<ÉÉÉÉ>/<fájl>`, `clips/<állomás>/<ÉÉÉÉ-HH-NN>/<részlet-azonosító><kiterjesztés>`
és `segment-copies/<állomás>/<ÉÉÉÉ-HH-NN>/<szegmensfájl>`, mind az S3-előtag
vagy az FTP-mappa alatt. Egy igazolt napi fájl második, eltérő változata a
kiterjesztés elé `.r2`, `.r3` … jelölést kap.

**Másolatok küldése.** A „Privát másolatok (S3 és FTP)” szakasz kész
részletet vagy lezárt szegmenst másol. Részletnél „A helyi részlet törlése a
másolat igazolása után” áthelyezést jelent: a helyi fájl csak azután törlődik,
hogy a másolatot ellenőrzőösszeggel vagy visszaolvasással igazoltuk, és csak
ha a fájl SHA-256 értéke még a feltöltöttével egyezik. Ehhez a jelenlegi
jelszó kell. Az áthelyezett részletnél „Csak az S3-ban tárolva” (vagy az
FTP-kiszolgálón) látszik; letöltése és megosztása ezt válaszolja: „A részlet
csak egy célhelyen van tárolva; előbb állítsa vissza”, a „Visszaállítás”
pedig visszatölti, ellenőrzi a méretét és SHA-256 értékét, és a helyére
teszi. Ugyanez igaz arra a csak másolt részletre is, amelynek a helyi fájlja
eltűnt, például üres lemezre való visszaállítás után. Amíg az áthelyezett
részlet egy másik elfogadott feltöltése (az Archive.org-ra vagy a másik
célhelyre) nem fejeződött be, a helyi fájl megmarad; csak annak befejezése,
sikertelensége vagy megszakítása után törlődik. A napi szabályok a
célhelyeiket a napi archívum űrlapján választják.

**Ellenőrzés.** `checksum`: az S3-méret egyezik, és az ETag az MD5-tel
(egyrészes feltöltés) vagy a helyben számolt többrészes ETaggel egyezik,
vagy az `x-amz-meta-oasa-sha256` metaadat egyezik a SHA-256 értékkel.
`download`: a másolat visszaolvasása és SHA-256 összevetése. `size` (FTP
alapértelmezés): csak a méret. Helyi fájl (áthelyezett részlet, napi fájl)
csak akkor törlődik, ha minden szükséges másolat `checksum`
vagy `download` szinten igazolt; a `size` ellenőrzésű FTP sosem enged
törlést, és az ezt törlési lehetőséggel együtt kérő napi szabályt a mentés
elutasítja.

**Sor és újrapróbálás.** A másolatok tartós sorban vannak, amelyet egyetlen
háttérfolyamat dolgoz fel egyenként, legfeljebb 200 aktív másolattal. A napi
archívum fájljainak másolatai nem számítanak bele, és sosem utasítjuk el őket,
így hosszú lemaradás vagy kiesés miatt egyetlen nap sem lesz sikertelen, és a
többi másolatnak is marad hely. A
128 MiB feletti fájlok S3 többrészes feltöltéssel mennek (64 MiB-os részek);
az FTP-feltöltés ideiglenes `.oasa-….part` névre kerül, `SIZE` ellenőrzés után
átnevezzük. Átmeneti hiba (elakadt vagy megszakadt kapcsolat, az FTP-szerver
TLS-kézfogása közben is) után 1 perc, 5 perc, 30 perc, 2 óra és 6 óra múlva
próbálkozunk újra, 8 próbálkozás után a másolat sikertelen; végleges hiba
(elutasított hitelesítés, hiányzó tároló, elutasított bejelentkezés, nem
ellenőrizhető FTP-tanúsítvány) azonnal sikertelen. Ha egy többrészes feltöltés
utolsó kérésére csak a válasz vész el, ellenőrizzük a tárolt objektumot, és
elfogadjuk, ha a teljes fájl az. Az újraindítás vagy beállításváltás miatt
megszakadt feltöltés `uncertain` lesz: előbb ellenőrizzük, és csak hiányzó vagy
eltérő másolatnál küldjük újra (a maradék többrészes feltöltést megszakítjuk).
Nagy feltöltés újraindítás után elölről kezdődik. A megszakadt kapcsolat után
ottmaradt félkész feltöltést (`.oasa-….part` fájl vagy befejezetlen többrészes
feltöltés) a következő próbálkozás előtt töröljük, a sikertelen másolatét pedig
az újrapróbálásakor, a lecserélésekor vagy a törlésekor. A sikertelen másolat
újrapróbálható vagy megszakítható. A távoli tárolás célhelyéről vissza nem
tölthető szegmens csak a saját másolatának sikertelen próbálkozása, a többit nem
tartja fel. A beállítatlan célhely másolata hibaüzenettel várakozik.

**Távoli másolat törlése.** A „Távoli másolat törlése” a jelenlegi jelszót
kéri. Ha nem maradna egyező helyi fájl, igazolt Archive.org feltöltés vagy
erősen ellenőrzött privát másolat, a „Másik egyező másolat nem igazolható;
törlés mégis” megerősítés is kell. Sikertelen vagy bizonytalan másolatnál
ez mindig szükséges, mert a távoli tartalom nem ismert. A helyi fájlt ehhez hash-eli; hiányzó
ujjlenyomat vagy csak méret szerinti ellenőrzés nem bizonyít másik példányt.
A törlést küldés előtt elmentjük, így összeomlás után is befejeződik;
a már nem létező másolat töröltnek számít. Ha a célhely véglegesen megtagadja a
törlést (például a kulcsnak nincs törlési joga), a másolat az okkal együtt
sikertelen lesz; a Mégse feladja a még várakozó törlést, például a beállításokból
eltávolított célhelynél. Hogy az ilyen másolat megvan-e még, nem tudható. Ha ez
egy részlet egyetlen példánya, az OASA újra megkeresi, és ha megvan,
visszaállítható.

**Megőrzés.** A függőben lévő, sikertelen, bizonytalan, törlés alatt álló
vagy ismeretlen állapotú privát másolathoz tartozó szegmenst a megőrzés
megtartja. A csak méret alapján ellenőrzött, illetve hiányzó vagy hibás
ujjlenyomatú másolat is védi a forrását.
A sikertelen másolatok védenek a sikeres újrapróbálásig vagy végleges
eltávolításig; az ellenőrzőösszeggel vagy visszaolvasással igazolt, törölt
vagy felülváltott másolat már nem védi. A függőben lévő, sikertelen, gyengén
ellenőrzött vagy helyi törlés alatt álló kiszervezés szintén védelmet ad.

**FTP-biztonság.** Explicit TLS ajánlott: ha az `AUTH TLS` elutasított, a
kliens sosem vált sima FTP-re, ellenőrzi a tanúsítványt (vagy a beállított
ujjlenyomatot; az ellenőrzés nem kapcsolható ki), védi az adatcsatornát
(`PROT P`), és újrahasznosítja hozzá a TLS-munkamenetet, ahogy a
`require_ssl_reuse` beállítású kiszolgálók kérik. Csak passzív mód van (EPSV,
majd PASV); a PASV-válasz címét figyelmen kívül hagyjuk, és a vezérlőkapcsolat
címét használjuk. A sima FTP (`OASA_FTP_TLS=none`) a jelszót és a hangot
titkosítatlanul küldi; erre a beállítás súgója, az állapot, a napló és a
felület is figyelmeztet.

**Költségek.** Adjon a tárolóhoz életciklus-szabályt, amely 1 nap után
megszakítja a befejezetlen többrészes feltöltéseket. Az olcsóbb tárolási
osztályok archívumhoz valók, de a GLACIER és DEEP_ARCHIVE letöltéses
ellenőrzéssel nem használható (az olvasáshoz visszaállítás kellene). A
letöltéses ellenőrzés a legtöbb szolgáltatónál kimenő forgalmi díjjal jár
(az R2-nél nem). Az `OASA_DESTINATION_KBPS` megakadályozza, hogy a
feltöltések kis feltöltési sávszélességnél elvegyék a helyet az élő
felvételtől; az Archive.org feltöltéseket nem korlátozza.

**Telegram.** Adminok a `/send FELADAT s3|ftp` paranccsal kész részlet privát
másolatát kérhetik; a bot sosem helyez át és nem töröl. A `/jobs` a legutóbbi
másolatokat is listázza.

**OASA_STATIONS.** Egy deklarált állomás minden napot másolhat:

```json
[{"slug":"vapor","name":"Vaporwaves","url":"https://ice.example/v-128-mp3",
  "archive":{"destinations":["s3"],"delete_recordings":true}}]
```

Az archive objektum a `period` (`day` vagy `hour`), `update_metadata`,
`late_transcripts`, `late_audio` és `skip_partial` mezőket is elfogadja;
mindegyikhez `upload` kell, és alapból ki vannak kapcsolva.

A `keep_day_files` megtartja a napi fájlokat; különben igazolás után
törlődnek. A `delete_recordings` csak a fent leírt, ellenőrzött távoli
másolat melletti helyi forráseltávolítást kéri. Minden felsorolt célhelynek beállítva kell lennie, és `size`
ellenőrzésű FTP-vel csak a `"keep_day_files": true` beállítás fogadható el
`delete_recordings` nélkül.

Korlátok: egy S3 és egy FTP célhely; fejlesztés közben valódi S3-szolgáltatót
vagy FTP-kiszolgálót nem teszteltünk (csak az utánzatokat és a dokumentált
AWS aláíráspéldákat); az FTP-listázás nem rekurzív; a GLACIER objektumok
olvasás előtt visszaállítást igényelnek.

## Az archívum kezelése: átnevezés, törlés, áthelyezés

Az adminok a webes felület **Archívumkezelés** részében, valamint az
állomás-, részlet- és napi archívum-táblázatok Átnevezés és Törlés gombjaival
kezelik az archívumot. Minden törlés és minden helyi fájlt felszabadító
áthelyezés a jelenlegi jelszót kéri (5 hibás próbálkozás után egy percig
zárolva), és minden változtatás előbb előnézetet mutat. Semmi sem vonható
vissza; kétség esetén előbb készítsen mentést.

### Mit lehet átnevezni

- **Részletek:** a cím és a letöltési fájlnév. A lemezen lévő fájl neve nem
  változik (`<exports>/<azonosító>.<kiterjesztés>`); a letöltési név
  kiterjesztése mindig a részlet valódi kiterjesztése. Az Archive.org-on már
  közzétett példányok neve marad.
- **Napi archívum napjai:** a cím. Újrarendereléskor (Újra) megmarad, és az
  Archive.org-on lévő napnál az elem címe a szokásos leírásfrissítéssel
  (ugyanazon ütemezett soron, mint a Frissítés) ott is frissül. Üres cím
  visszaállítja a generált címet. A régi elemazonosítók nem változnak.
- **Állomások:** a név azonnal; az azonosító (és vele a `recordings/<az>`,
  `exports/daily/<az>` és `exports/index/<az>` mappanév) feladatként. A
  feladat először megvárja, amíg az állomás fájljait használó futó munkák
  (részlet, átirat, feltöltés, éppen készülő nap vagy óra, távoli hang
  letöltése) befejeződnek; ez órákig is tarthat, és az állomás közben tovább
  rögzít. Ezután az állomás rögzítése rövid időre leáll, és a feladat végén
  újraindul; a csak a távoli tárhelyen lévő hang ebben a pillanatban nem
  játszható le. Ha a várakozás 6 óránál tovább tart, a feladat sikertelen lesz, és
  semmi sem változik. Nem
  módosítható az azonosító az `OASA_STATIONS`-ban megadott állomásoknál (ott
  módosítsa), foglalt vagy már létező mappájú azonosítóra, és ha az állomás
  egyes felvételei a mappáján kívül vannak (régi elrendezés). A kiegészítő
  streamek megtartják azonosítójukat. A csak címeket gyűjtő állomások TXT
  naplói az állomás mappájában vannak és vele együtt költöznek; az állomás
  indexe az új néven újraépül.

### Részletek, napok és időszakok törlése

- **Részlet:** törli a fájlt és a megosztási linkjeit. A sor sírkőként
  (`deleted` állapot) megmarad és rejtett; az Archive.org-on lévő példányok
  nyilvánosak maradnak. Készülő vagy feltöltés alatt álló részlet nem
  törölhető.
- **Nap:** törli a nap helyi fájljait (hang, jegyzetek, metaadatfájlok, TXT
  címfájlok). Az a nap, amely sehová sem került fel, `deleted` állapotú lesz,
  és az Újra gomb újra elkészíti a felvételekből; az Archive.org-on vagy
  privát tárhelyen is meglévő nap megtartja állapotát és példányait.
  Renderelés vagy feltöltés alatt álló nap nem törölhető.
- **Egy nap Archive.org-fájljai:** csak `OASA_ARCHIVE_REMOTE_DELETE=true`
  mellett és a külön megerősítő jelölőnégyzettel. Az OASA minden fájlnév
  legutóbbi fájlját IA-S3 `DELETE` kéréssel (`x-archive-cascade-delete: 1`)
  törli, leállítja az elem minden automatikus frissítését (átiratok,
  összefoglalók, későbbi hang, metaadatfájlok és a leírás), amíg a napot az Újra
  gomb újra nem archiválja (a kiszolgálón még változatlanul meglévő napi és
  órafájlok újra feltöltődnek, a többi újra elkészül), majd 5 percenként
  ellenőrzi a nyilvános metaadatokat, amíg a fájlok eltűnnek a listából
  (legfeljebb 48 óráig, utána a feladat sikertelen és újraindítható). A
  törlések a feltöltési sor ütemezésén mennek át: menetenként egy, mindegyik
  `check_limit` után (semmi nem megy ki, amíg az Archive.org a fiókot a
  korlát felett jelenti, vagy az ellenőrzés sikertelen), a lassítási
  várakozást, a legkisebb időközt, az elemenkénti időközt és a napi
  fájlkorlátot betartva, és mindegyik írásnak számít a sor állapotában, így
  a következő feltöltés is kivárja. Egy 26 órás fájlból álló nap így az
  alapértelmezett időközökkel körülbelül egy órát vesz igénybe; a feladat
  közben függőben marad. Az
  Archive.org aszinkron dolgozza fel a törlést; az elem oldala, metaadatai és
  előzményei megmaradnak. Ezt csak tesztkiszolgálón próbáltuk ki, magán az
  Archive.org-on nem.
- **Időszak** (Archívumkezelés → Felvételek törlése): a **teljesen** az
  időszakba eső szegmenseket törli. A csak részben beleeső szegmensek
  megmaradnak, így a törölt rész mindkét szélén legfeljebb egy szegmensnyivel
  rövidebb lehet; az előnézet ezeket részlegesként mutatja. A még szükséges
  szegmensek pontosan úgy maradnak meg, mint a megőrzésnél (közzétett vagy
  másolás alatt álló, függő részletek és átiratok, a napi archívumnak még
  kellő napok), és a hiányzó fájlú sorok is megmaradnak, jelentve. A törlés
  ugyanazt az összeomlásbiztos utat használja, mint a megőrzés (előbb
  naplósor, aztán a fájl), `manual` okkal. **Nem** kell hozzá
  `OASA_RETENTION_DELETE`, az csak az automatikus törlést engedélyezi; itt a
  jelszó a megerősítés. „A műsorváltozások is…” bejelölésével az időszak
  címei is törlődnek, és a befejezett napok TXT címnaplói és napi
  metaadatfájljai újraépülnek. Az időszak UTC-ben adandó meg, legfeljebb
  366 nap.

### Állomás törlése

Az Állomás → Törlés megmutatja, mi törlődik (felvételek, részletek, napok,
átiratok, műsorváltozások, közzétett szegmensek, másolatok), és a jelszó
mellett az állomás azonosítójának újbóli beírását kéri. Kiegészítő
streamekkel rendelkező állomás csak azokkal együtt törölhető
(jelölőnégyzet); az azokkal együtt törlődő adatokat is felsorolja. Az
`OASA_STATIONS`-ban megadott és a befejezetlen feltöltésű állomások nem
törölhetők. A feladat megvárja, amíg semmi sem használja az állomás fájljait,
leállítja a rögzítését, törli a részleteit, a
műveleti naplóba írja Archive.org- és privátmásolat-előzményeit, törli az
indexsorait, átnevezi, majd eltávolítja a mappáit, végül törli az állomás
sorát mindennel együtt, ami hozzá tartozik. Az Archive.org-on és a privát
tárhelyeken lévő példányok nem törlődnek.

### Felvételek áthelyezése másik állomáshoz

Az Archívumkezelés → Áthelyezés másik állomáshoz az időszakba teljesen eső
szegmenseket a célállomáshoz helyezi (például rossz állomáshoz rögzített
felvételeket). Minden fájl kemény linkként (vagy ha a fájlrendszer nem tud
linkelni, fsync-kel másolva) a `recordings/<cél>/moved-<feladat>/<futás>/`
mappába kerül, a szegmenssor egy tranzakcióban költözik, a régi fájl pedig
egy `moved` naplósoron át törlődik, így a régi futás könyvtárának
helyreállítása átugorja. A szegmensazonosítók megmaradnak, így a
közzétételi és lezárási sorok követik. „A műsorváltozások is…”
bejelölésével a címek és lefedettségük pontosan az áthelyezett időszakokra
költöznek. A már archivált napok, részletek és átiratok nem változnak; az
előnézet felsorolja az elavult napokat, ezeknél használja az Újra gombot.
Azok a szegmensek, amelyek helyi példányát a kiszervezés már törölte, nem
helyezhetők át: a régi állomásnál maradnak, és a feladatok táblázata
kihagyottként számolja őket.

### Felvételek áthelyezése másik tárhelyre

Beállított szegmens-kiszervezéssel (`OASA_OFFLOAD_DESTINATION`, lásd
[Biztonsági mentés és távoli tárolás](#biztonsági-mentés-és-távoli-tárolás))
az Archívumkezelés → Áthelyezés másik tárhelyre egy időszak szegmenseit a
kiszervezési célra másolja, megvárja minden másolat ellenőrzését, és „A
helyi példány törlése ellenőrzés után” bejelölésével a kiszervezés
motorján át törli a helyi fájlokat. A szegmensek az idővonalon maradnak, és
igény szerint letöltődnek. Az Archive.org nem kiszervezési cél.

Az időszak lezárult napjainak címnaplói
(`<recordings>/<slug>/metadata/ÉÉÉÉ-HH-NN.txt`) is átmásolódnak
`metadata/<slug>/<ÉÉÉÉ>/<nap>.txt` néven, a célhelyi másolási soron át; olyan
időszak is áthelyezhető, amelyben csak címnaplók vannak, szegmensek nincsenek
(csak címeket gyűjtő állomás). A feladat akkor fejeződik be, amikor mindegyik
a sorba került; ha a másolási sor megtelt, megvárja, amíg hely szabadul fel. A
változatlan naplót nem másoljuk kétszer; a megváltozott naplót (például egy
időszak törlése vagy áthelyezése után) ugyanazon a néven újra átmásoljuk. A
helyi címnaplókat sem a kiszervezés, sem a megőrzés nem törli automatikusan. A napi
archiválási szabállyal rendelkező, csak címeket gyűjtő állomások a nap
`-titles.txt` fájlját és metaadatfájljait is elküldik a szabály célhelyeire.

### Az adatkönyvtár áthelyezése

Az adatkönyvtár (`OASA_STORAGE`) offline helyezhető át:

1. Állítsa le a szolgáltatást: `systemctl stop oasa` (Docker:
   `docker compose stop`).
2. Futtassa az `oasa move-storage /uj/konyvtar` parancsot a szolgáltatás
   felhasználójaként, ugyanazzal a környezettel (Docker: egyszeri konténer
   mindkét kötettel). Az összes fájlnak plusz 5%-nak és az adatbázisnak
   kell hely. Minden fájlt fsync-kel másol, az adatbázisról `VACUUM INTO`
   pillanatképet készít, átírja az abszolút útvonalakat az új adatbázisban,
   minden fájlt SHA-256-tal ellenőriz, megnézi, hogy egyetlen útvonal sem mutat
   már a régi könyvtárra, és lefuttatja a
   `PRAGMA integrity_check`-et. Megszakadt másolás újrafuttatva folytatódik,
   és ekkor már csak a hiányzó fájloknak kell hely.
3. Állítsa be: `OASA_STORAGE=/uj/konyvtar` (például az `oasa.env`-ben).
4. A systemd szolgáltatásnál engedélyezze az írást az új könyvtárba. Az
   egység csak az adattárba enged írni (`ReadWritePaths`), ezért e lépés
   nélkül a szolgáltatás „read-only file system” hibával leáll. Futtassa újra
   az `install.sh` telepítőt, amely az `oasa.env` fájlból veszi a könyvtárat,
   vagy a `sudo systemctl edit oasa` paranccsal adja hozzá:

   ```ini
   [Service]
   ReadWritePaths=/uj/konyvtar
   ```

   A `/home`, a `/root` és a `/run/user` alatti könyvtár ezzel az egységgel
   nem használható.
5. Indítsa el a szolgáltatást, és ellenőrizze az archívumot.
6. Állítsa le a szolgáltatást, és törölje a régi példányt:
   `oasa delete-old-storage /regi/konyvtar`; a régi útvonalat újra be kell
   gépelni. Nem számít, ha a szolgáltatás közben az új könyvtárban fájlokat
   módosított vagy törölt. A régi példány megmarad, ha az áthelyezés után
   fájl került bele, vagy ha egy, az új adatbázisban szereplő felvétel az új
   könyvtárból hiányzik, de a régiben még megvan. Ha a szolgáltatás
   felhasználója magát a könyvtárat nem törölheti (mint a `/var/lib/oasa`
   esetén), vagy az csatolási pont, csak a tartalma törlődik. A megszakadt
   törlés újrafuttatva folytatódik.

Törlésig a régi könyvtárban `.oasa-moved-to.json` jelölő van, és a
szolgáltatás nem indul el rajta, így tévedésből sem rögzít a régi
példányba. Ha a könyvtár régi mentését állítja vissza, ezt a jelölőt kézzel
törölje. A régi könyvtáron kívüli, régebbi elrendezésű útvonalakat a parancs
jelzi és változatlanul hagyja.

### Feladatok, összeomlás és a műveleti napló

A törlések és áthelyezések feladatként futnak (Archívumkezelés → feladatok
táblázata) haladásjelzéssel, a sikerteleneknél Újra, a fájlokat még nem
módosítóknál Mégse gombbal. Minden feladat rögzíti a befejezett fázist;
összeomlás vagy újraindítás után onnan folytatódik, és egy lépés
megismétlése ártalmatlan. Az azonosító módosítása és az állomás törlése
**karbantartásba** teszi az állomást: minden háttérfolyamat kihagyja, amíg a
feladat be nem fejeződik (vagy még a módosítások előtt meg nem hiúsul).
Az éppen feltöltésre előkészített fájlt ilyenkor nem küldi el, hanem az új
mappából készíti elő újra.
Az állomás tovább rögzít, amíg a feladat a futó munkákra vár, a vele együtt
törölt kiegészítő streamek munkáira is; csak átnevezéskor az utolsó lépés
idejére, törléskor az első fájl törlése előtt áll le. Ha a feladatot ez előtt
megszakítják vagy meghiúsul, az állomás tovább rögzít, az Újra pedig ismét
megvárja a munkákat és leállítja a rögzítést. Ha az átnevezés egy mappa
áthelyezése után hiúsul meg, az állomás karbantartásban marad, amíg az Újra be
nem fejezi. Amíg az adatbázis zárolt vagy betelt a lemeze, a feladat 10
másodpercenként újra próbálkozik, és csak egy óra után hiúsul meg.

A műveleti napló (Archívumkezelés → Műveleti napló, `GET /api/audit`)
rögzíti, ki kérte és ki erősítette meg az egyes műveleteket és hogyan
végződtek, valamint a megőrzés, a napi archívum, a mentések ritkítása és a
privát másolatok törléseit. Jelszót vagy fájltartalmat sosem tartalmaz, és
sosem törlődik.

### Telegram

`OASA_TELEGRAM_MANAGE=true` mellett a Telegram-adminok használhatják a
`/delete_clip FELADAT`, `/delete_day AZONOSÍTÓ NAP [remote]` és
`/delete_range AZONOSÍTÓ KEZDET VÉG` (legfeljebb 7 nap) parancsokat. A parancs
csak kérést hoz létre és megmutatja, mit törölne; a törlés a
`/confirm op-tg…` paranccsal vagy a Megerősítés gombbal indul 10 percen
belül, és csak a kérő admin erősítheti meg ugyanabban a chatben. A
`/cancel_op` visszavonja a kérést, az `/ops` a legutóbbi feladatokat
listázza. Állomás törlése, az átnevezések és az áthelyezések csak a webes
felületen érhetők el. Csoportos chatben a többi tag is látja az
összefoglalókat.

## Hibrid előtér és Telegram

A felvétel, SQLite, fájlok és export-/feltöltési sorok mindig tartós,
folyamatosan futó workerre tartoznak. A rövid életű függvény nem alkalmas
folyamatos felvételre. Az `oasa-frontend` állapot nélküli HTTP-folyamat;
az `OASA_BACKEND_URL` HTTPS worker origin és az egyező, legalább 32
karakteres `OASA_BACKEND_SECRET` szükséges mindkét oldalon. A worker
`OASA_SECURE_COOKIES=true` beállítást is igényel. A külső és worker oldali
TLS-t megbízható reverse proxy zárja le; csak a frontend férjen hozzá a
worker végpontjához. Az alap előtér-cím `127.0.0.1:8080`, felülírása:
`OASA_FRONTEND_LISTEN`. Az `internal/server.NewFrontendProxy` és
`internal/telegram.NewProxy` azonos modulon belüli adapterben közvetlenül
HTTP handlerként is használható. Konkrét felhőszolgáltatói adapter vagy
telepítés nincs mellékelve. A munkamenetek a worker memóriájában vannak;
újraindításkor új bejelentkezés szükséges.

Az `oasa-frontend` sima HTTP-t beszél, ezért rendszerint áll előtte egy
HTTPS-proxy, és további beállítás nélkül minden IP-címenkénti korlátban ez a
proxy számít az egyetlen látogatónak: egy idegen percenként öt sikertelen
belépéssel mindenkit kizárhat a belépésből. Az előtér környezetében az
`OASA_FRONTEND_TRUSTED_PROXIES` változóban adja meg azokat a címeket,
amelyekről ez a proxy csatlakozik (vesszővel elválasztott IP-címek vagy
CIDR-tartományok): ugyanazon a gépen futó Caddynél `127.0.0.1`, vagy ha az
előtér olyan konténerben fut, amelynek portja a gép loopback címén van
közzétéve, a Docker-híd átjárója, rendszerint `172.17.0.1`. A felhős és az
Alpine-kép továbbadja a változót az előtérnek. A látogató címe ekkor az
`X-Forwarded-For` fejlécből származik: jobbról az első olyan cím, amely nem
megbízható proxyé. Csak olyan proxyt adjon meg, amely az általa látott címet
hozzáfűzi ehhez a fejléchez, és soha ne olyan tartományt, ahonnan látogatók is
csatlakozhatnak, mert ők így megválaszthatnák, melyik cím számítson. Más féltől
érkező kérésnél a fejléc figyelmen kívül marad. Érvénytelen értékkel az előtér
nem indul el. A változót csak a környezetből olvassa; a beállítások oldalán nem
szerepel. Az `OASA_TRUSTED_PROXIES` beállítás ugyanezt adja annak a workernek,
amelyet a proxy közvetlenül ér el (lásd
[HTTPS reverse proxy](#https-reverse-proxy-caddy)); az előtéren át érkező látogató
címét soha nem változtatja meg.

A Telegram BotFatherrel létrehozott tokenjét csak a workeren állítsa be
`OASA_TELEGRAM_TOKEN` néven. Szükséges még az
`OASA_TELEGRAM_SECRET` (16–256 betű/szám/kötőjel/aláhúzás),
`OASA_TELEGRAM_USERS` és `OASA_TELEGRAM_CHATS` (vesszővel elválasztott
azonosítók), opcionálisan `OASA_TELEGRAM_ADMINS`,
`OASA_TELEGRAM_BOT_NAME` és `OASA_TELEGRAM_ALERT_CHATS` (riasztások,
lásd lent). Az admin is legyen engedélyezett felhasználó.
A webhook URL HTTPS legyen; hibrid módban az előtéren és workeren közös,
eltérő `OASA_TELEGRAM_WORKER_SECRET` is szükséges. A webhook regisztrálása
üzemeltetői feladat; a bot nem indíthat beszélgetést, amíg a felhasználó
nem kezdte el. A kérések tartós elfogadás után kapnak választ, a
felvételi parancsok adminhoz kötöttek. A jelenlegi parancsok: `/help`,
`/start`, `/stations`, `/now ID`, `/history ID`, `/archives ID`,
`/timeline ID [ÉÉÉÉ-HH-NN]`, `/jobs`, `/clips [OLDAL]`, `/get FELADAT`,
`/days ID [OLDAL]`, `/day ID ÉÉÉÉ-HH-NN`, `/metalog ID ÉÉÉÉ-HH-NN [tracklist|timestamps]` (lásd „Letöltés a boton
keresztül”), `/programmes ID [DÁTUM] [OLDAL]` (egy UTC-nap műsorújsága,
oldalanként 15 adás az azonosítóval és a rögzített hányaddal; a megfigyelt
adások `~` jelet kapnak), `/programme_clip ADÁS` (admin; részlet egy
teljesen rögzített, legfeljebb 12 órás adásból, az adás címével),
`/start_recording ID`, `/stop_recording ID`, `/clip ID KEZDET VÉG` (az
`OASA_CLIP_FORMAT` formátumában, alapértelmezés szerint MP3 192k), azonos
argumentumokkal a `/clip_mp3`, `/clip_opus`, `/clip_flac` és `/clip_copy` (MP3
192k, Opus 96k, FLAC, illetve az eredeti formátum újrakódolás nélkül), valamint
`/share FELADAT` a kész
részlethez (`OASA_SHARE_LINK_HOURS` óráig, alapértelmezés szerint 24 óráig
érvényes, bárki által használható link; a `/get` és a `/day`
linkjeihez hasonlóan csak admin kapja, csak privát csevegésben, és csak ha a
letöltési szabály nem `off`). A bot mindig az alapértelmezett bitrátát, csatornaszámot és
mintavételt használja; más beállításhoz a webes felületet használja. A `/clip` és a `/transcribe`
KEZDET és VÉG értéke lehet eltolás nélküli állomásidő (`2026-03-01T14:00`, a
másodperc elhagyható) vagy `Z`-vel, illetve eltolással megadott RFC3339 idő;
a két időnek azonos formájúnak kell lennie. A `/history` és az `/archives`
állomásidőt és UTC-t mutat, a `/now` azt is, mióta szól az aktuális cím, a
`/stations` pedig az állomások helyét.
Az utóbbi négy parancs adminjogot igényel. A műsorlista és archívum
parancs opcionális oldalszámot és navigációs gombokat is támogat.
A hiányzó vagy hibás argumentumú parancsra a `/help` megfelelő sora a válasz,
az ismeretlen parancsra pedig a `/help` ajánlása. Sima szövegre, más
felhasználó admin parancsára, valamint nem engedélyezett feladónak vagy
chatnek nincs válasz. Csoportban a hibás parancsra csak akkor jön válasz, ha
megnevezi a botot (`/now@SajatBot`, beállított `OASA_TELEGRAM_BOT_NAME`
mellett).
A `/timeline` egy UTC-nap felvételi lefedettségét mutatja két, 12 órás
cellasorban (█ rögzítve, ▒ részben, ░ kevés, · semmi), a rögzített
összidőt, a mentett részek számát és legfeljebb 10 kimaradást (UTC), valamint
az `OASA_PUBLIC_URL` beállításakor egy linket a nap webes nézetére; nap
nélkül a mai napot mutatja mostanáig. Csak olvas, és minden engedélyezett
felhasználó használhatja. A rögzítésfigyelésen kívüli értesítések és az
Archive.org-közzététel a botban nem érhető el; a `/share` letöltési
linket ad. A létrehozás és megosztás nem azonos a nyilvános
Archive.org-közzététellel.
Üzenetküldési bizonytalanságnál nincs vak automatikus ismétlés.

## Üzemeltetési korlátok

Linuxon egy nem privilegizált systemd szolgáltatás `Restart=on-failure`
beállítással és az adattárhoz írási joggal indítható. A folyamat SIGTERM-re
leállítja a workereket; a [deploy/oasa.service](../deploy/oasa.service) példa
csak fájl, nem telepít szolgáltatást. A példa az `oasa` rendszerfelhasználót,
az `/usr/local/bin/oasa` binárist, az `/etc/oasa/oasa.env` csak az
üzemeltető számára olvasható konfigurációt és az `OASA_STORAGE=/var/lib/oasa`
adattárat feltételezi; ezeket az üzemeltetőnek kell létrehoznia.
Az adattár legyen tartós kötet, ne a bináris könyvtára. Internetes
eléréshez HTTPS reverse proxy, erős hitelesítés, korlátozott hálózati
hozzáférés, `OASA_SECURE_COOKIES=true` és a megosztási URL-ek naplókból
történő kitakarása szükséges. A menedzsment API-t ne tegye közvetlenül
nyilvánossá. Az opcionális [Dockerfile](../Dockerfile) és
[Compose-példa](../deploy/compose.yaml) Linux host hálózatot használ, így a
loopback-cím a hostról, de nem közvetlenül az internetről érhető el. A
`deploy/oasa.env` helyi, nem verziókezelt titokfájl szükséges. A `oasa-data`
névvel jelölt tartós kötetet ne törölje frissítéskor; meglévő adattár
használatakor a 10001-es UID-nek írási jog kell. A képfájlt és az ideiglenes
adattáras helyi indítást Linuxon ellenőriztük; a tartós kötet, Compose-os
üzem és konkrét felhőszolgáltatói telepítés még nincs validálva.

### Kapacitás és korlátok

Az állomásrész „Kapacitás és terhelés” része mutatja, hány rögzítő fut,
mekkora részét használják az összes CPU-magnak, mekkora a bejövő
sávszélességük és mennyit írnak másodpercenként, rögzítőnként és összesen,
valamint a gép mért Opus-sebességét. A változatlanul másolt (és a
veszteségmentesen FLAC-ba újrakódolt FLAC) adatfolyam bejövő sebességét az
utolsó percben kiírt bájtokból mérjük, így az ismeretlen vizsgált bitrátájú
FLAC adatfolyam is néhány másodperc után mutat értéket; az átkódolt
adatfolyamnál a vizsgált forrásbitráta látszik, mert a forrást az FFmpeg maga
olvassa, a fogadott bájtok nem figyelhetők meg. A CPU-t minden
FFmpeg folyamatnál a `/proc`-ból olvassuk (csak Linuxon; máshol ismeretlen);
a kiírt mennyiség a futás hangfájljainak átlagos növekedése a rögzítés
indulása óta, ezért a sok szerver által csatlakozáskor küldött löket miatt az
első percekben magasabbnak látszik.

Új rögzítő indítását elutasítjuk, ha valamelyik korlát betelt:

- `OASA_MAX_RECORDERS`: egyszerre futó rögzítők legnagyobb száma
  (alapértelmezés `0`, nincs korlát);
- `OASA_MAX_RECORDER_CPU`: a futó rögzítők mért CPU-használata az összes mag
  százalékában (alapértelmezés `80`; `0` kikapcsolja);
- `OASA_MAX_INPUT_KBPS`: teljes bejövő sávszélesség az új állomás utoljára
  ismert bitrátájával együtt (alapértelmezés `0`, nincs korlát).

Az elutasított indítás az állomásnál látszik („Nem indult el: elérte a
rögzítési kapacitás korlátját”), és a tartós indítási kérés 30
másodpercenként újrapróbálja, így a kapacitás felszabadulásakor elindul. Az
az állomás, amelynél csak az „Indítás szerverindításkor” van bejelölve, akkor
kap ilyen kérést, ha induláskor egy korlát elutasítja; onnantól a szerverrel
együtt indul, amíg le nem állítja, akkor is, ha a jelölést közben törli. A
futó felvételt korlát miatt sosem állítjuk le, és a futó rögzítő
újracsatlakozását sem korlátozzuk. A CPU-érték mért, nem előrejelzett: a még
csatlakozó rögzítők mellett induló újabb rögzítő egy ideig a korlát fölé
viheti az összeget. A kódolási erőfeszítés (lásd formátumválasztás) ettől
függetlenül a magok negyede alatt tartja a tervezett kódolási terhelést.

### Szálak és sebességkorlátok

Minden pontnak, ahol az OASA párhuzamosan dolgozik, illetve kéréseket küld
vagy fogad, van beállítása; a szándékosan rögzített pontok lent olvashatók. Az
alapértékek megegyeznek a korábbi beépített
működéssel; ezeket regressziós teszt sorolja fel. A Beállítások
„Teljesítmény”, „Biztonság” és „Hálózat” csoportjában találhatók, és az
Alkalmazással lépnek életbe (ez a folyamaton belüli újraindítás, amely a
rögzítőket is újraindítja; más semmi nem szakítja meg a rögzítést).

Teljesítmény (szálak és párhuzamosság):

| Beállítás | Alapérték | Tartomány | Hatás |
| --- | --- | --- | --- |
| `OASA_FFMPEG_THREADS` | `0` | 0–64 | `-threads` az exportokhoz, részletekhez, napi archívumokhoz, a FLAC újrakódolásához, a beszédhanghoz és az átkódoló (Opus vagy FLAC) rögzítőkhöz (ezeknél a következő indításuktól, például az Alkalmazás után); `0` esetén az FFmpeg dönt. A streammásolást, a másoló rögzítőket is beleértve, nem érinti. |
| `OASA_EXPORT_WORKERS` | `1` | 1–16 | Egyszerre futó export- és részletfeladatok. |
| `OASA_RENDER_WORKERS` | `1` | 1–8 | Egyszerre előállított napi archívumok. |
| `OASA_INDEX_WORKERS` | `0` | 0–64 | Az összes rögzítőn együtt egyszerre indexelt és vizsgált lezárt szegmensek; `0` esetén minden rögzítő a saját szegmenseit indexeli, mint korábban. Kis érték terhelt gépen késleltetheti az indexelést: amíg minden hely foglalt, a futó rögzítő kihagyja az indexelést, és a következő ellenőrzéskor újra próbálkozik, így a felügyelete (leállítás, Alkalmazás, elakadás észlelése) soha nem vár. Csak a futás vége utáni utolsó indexelés vár helyre (legfeljebb 30 másodpercig). |
| `OASA_FINDER_PARALLEL` | `6` | 1–16 | Egyszerre futó jelöltvizsgálatok stream-keresésenként; az egy adagnál (16) több találatot adó címtárkeresés kétszer ennyit vizsgál. |
| `OASA_FINDER_MAX_REQUESTS` | `1` | 1–8 | Egyszerre futó stream-keresések; a többit 429-cel utasítja el. |
| `OASA_EPG_PARALLEL` | `1` | 1–8 | Egyszerre frissített műsorforrások (az egy XMLTV-letöltésen osztozó források együtt maradnak). |
| `OASA_OBSERVER_PARALLEL` | `4` | 1–16 | Az Icecast-megfigyelő által egyszerre lekérdezett állapotoldalak. |
| `OASA_UPLOAD_PARALLEL` | `1` | 1–8 | Egyidejű feltöltések S3- vagy FTP-célhelyenként. Az Archive.org-ra fiókonként mindig egy feltöltés megy, mert ezt kérik az ütemezési szabályai; a beállítás ezt nem emelheti meg. |
| `OASA_TRANSCRIBE_PARALLEL` | `1` | 1–8 | Egyidejű átiratfeladatok; az `OASA_WHISPER_THREADS` feladatonként érvényes. |

A `GOMAXPROCS` nem beállítás: a Go futtatókörnyezet saját környezeti
változója (hány CPU-magot használhat egyszerre a Go-kód), a szolgáltatás
környezetében adható meg.

Biztonság (bejövő korlátok). Minden korlátozott válasz HTTP 429
`Retry-After` fejléccel. A korlátok memóriában tárolt tokenvödrök
munkamenet, felhasználó vagy IP-cím szerint; a táblák korlátosak (10 000
kulcs), a tétlen kulcsok kikerülnek, így támadás alatt is korlátos a
memóriahasználat. Újraindításkor nullázódnak, de a sikertelen belépések és
jelszó-megerősítések számlálása a beállítások alkalmazásakor megmarad. A
táblázat utolsó három beállítása nem sebességkorlát: a bejelentkezés és a
megosztási link időtartamát, valamint a megbízható proxykat adják meg.

| Beállítás | Alapérték | Hatás |
| --- | --- | --- |
| `OASA_LOGIN_RATE` | `5` | 1–100; a módosításához a jelenlegi jelszó kell (🔒), mert ennek a jelszónak a próbálgatását is ez korlátozza. Sikertelen belépések IP-címenként és belépési azonosítónként (valamint sikertelen jelszó-megerősítések felhasználónként) egy percen belül; ezután a további kísérletek a perc leteltéig elutasításra kerülnek. Az azonosítónkénti számlálás megállítja az egy fiókra sok címről érkező próbálgatást; ennek ára, hogy ilyenkor a fiók valódi tulajdonosa is kizárul a perc hátralevő részére. |
| `OASA_API_RATE`, `OASA_API_BURST` | `600`, `120` | API-kérések percenként munkamenetenként, lökettel. `0` kikapcsolja. |
| `OASA_DOWNLOAD_RATE` | `600` | Letöltési és lejátszási kérések percenként munkamenetenként (minden lejátszott szegmens számít). Ezek nem számítanak az API-korlátba. |
| `OASA_DOWNLOAD_KBPS` | `0` | Sávszélesség letöltési vagy lejátszási folyamonként, a megosztott linkeket is beleértve; `0`: nincs korlát. |
| `OASA_DOWNLOAD_PARALLEL` | `0` | Egyidejű letöltések felhasználónként (megosztott linkeknél IP-címenként); `0`: nincs korlát. |
| `OASA_TELEGRAM_RATE` | `0` (ki) | Bot-parancsok felhasználónként percenként. A korlát felett a bot egyszer válaszol („túl sok kérés, várjon N másodpercet”), majd a felhasználó parancsait csendben figyelmen kívül hagyja, amíg a korlát ismét engedi. A beágyazott gombok megnyomása (lapozás egy válaszban) nem számít bele. |
| `OASA_SHARE_RATE` | `0` (ki) | Kérések megosztott és nyilvános linkekre IP-címenként percenként. |
| `OASA_SESSION_HOURS` | `12` | 1–720 (🔒). Ennyi óráig tart egy bejelentkezés a webes felületen; a rövidebb idő alkalmazáskor a meglévő bejelentkezéseket is megrövidíti, a hosszabb az új bejelentkezésekre érvényes. A program újraindítása minden bejelentkezést megszüntet, az Alkalmazás nem. Egy fiókhoz egyszerre legfeljebb 20 bejelentkezés tartozhat; az újabb a legrégebbit szünteti meg. |
| `OASA_SHARE_LINK_HOURS` | `24` | 1–168 (🔒). Ennyi óráig működik a webes felületen vagy a bottal készített új megosztási link. Az API-kérés más időt is kérhet (60 másodperctől 7 napig). |
| `OASA_TRUSTED_PROXIES` | üres | Legfeljebb 16 IP-cím vagy CIDR-tartomány (🔒). Azok a reverse proxyk, amelyek `X-Forwarded-For` fejléce megnevezi a látogatót; lásd [HTTPS reverse proxy](#https-reverse-proxy-caddy). |

Az API- és a letöltési korlát korábban nem létezett; munkamenetenként
számítanak, és bőkezűek, így a szokásos használat (a felület 10
másodpercenként frissít) nem éri el őket. `0` értékkel visszaáll a korábbi
korlátlan működés. A bot-parancs- és a megosztási korlát alapértelmezés
szerint ki van kapcsolva, ahogy létezésük előtt. Reverse proxy mögött minden
kérés a proxy címéről érkezik, így az IP-címenkénti korlátok
(`OASA_SHARE_RATE`, megosztott linkeknél az `OASA_DOWNLOAD_PARALLEL`, az
`OASA_LOGIN_RATE` IP-címes része) az összes látogatóra együtt érvényesek, hacsak
az `OASA_TRUSTED_PROXIES` meg nem nevezi a proxyt; enélkül ott
hagyja az `OASA_SHARE_RATE` értékét `0`-n. A hibrid előtér (`oasa-frontend`) a
hozzá csatlakozó fél címét adja át a workernek, egy fejlécben, amelyet a worker
csak a háttérkiszolgáló titkával együtt fogad el. Ez az előtte álló
HTTPS-proxy címe, hacsak az `OASA_FRONTEND_TRUSTED_PROXIES` meg nem nevezi ezt
a proxyt; akkor minden látogató a saját címe szerint számít (lásd
[Hibrid előtér és Telegram](#hibrid-előtér-és-telegram)).

Hálózat (kimenő korlátok):

| Beállítás | Alapérték | Hatás |
| --- | --- | --- |
| `OASA_SCRAPE_RATE` | `30` | Kérések webkiszolgálónként percenként (10-es lökettel); kiszolgálónként egy vödör, amelyen a stream-kereső, a műsorújság oldalai és hírcsatornái, az Icecast-megfigyelő és a címtárak osztoznak. Az állomás HLS-streamjének olvasása ID3-címekhez nem kaparás, nem számít bele. A stream-kereső jelöltjeinek vizsgálata (kérésenként legfeljebb 32-es adag) streameket olvas, nem oldalakat, ezért szintén nem számít bele; ahogy az onlinestream.live csatornáinak lejátszási listái sem (keresésenként legfeljebb 20), amelyek csak streamekre mutatnak. Az Icecast-megfigyelő minden állapot-lekérdezése egy kérésnek számít: az egy gépnéven lévő több figyelt szerver (például egy állomásonként külön portot használó Centova-szerver) egy vödrön osztozik, ezért ilyenkor emelje a korlátot, vagy ritkítsa a lekérdezésüket. A saját dokumentált szabályokkal rendelkező címtárak azokat felső korlátként megtartják. Az a kérés, amelynek várakozása tovább tartana a saját időkorlátjánál, azonnal hibával zárul, a félbehagyott kérés pedig visszaadja a helyét, így nem terheli a kiszolgálót. |
| `OASA_UPLOAD_KBPS` | `0` | Feltöltési sávszélesség célhelyenként, az oda irányuló párhuzamos feltöltések osztoznak rajta; `0`: nincs korlát. Az Archive.org-feltöltésekre és az S3- és FTP-célhelyekre vonatkozik, a feltöltésenkénti `OASA_DESTINATION_KBPS` mellett. Az adatkorlátok ettől függetlenül érvényesek. |
| `OASA_TELEGRAM_SEND_RATE` | `30` | Bot API-üzenetek és -fájlok összesen másodpercenként (1–30; a 30 a Telegram korlátja). |
| `OASA_TELEGRAM_CHAT_RATE` | `60` | Üzenetek csevegésenként percenként (1–60; csoportokban legfeljebb 20, a Telegram korlátai). Ha a Telegram `429` válaszban `retry_after` értéket ad (legfeljebb egy órát), minden küldés ennyit vár, bármelyik csevegésbe szól; az a küldés, amelynek saját határideje rövidebb, várakozás helyett hibával zárul. |

Az Archive.org ütemezése (fiókonként egyszerre egy feltöltés) a helyén
marad; egyik beállítás sem lazít rajta.

A kapacitáspanel mutatja a munkakészleteket (fut, várakozik és a méret; a
várakozók közé az adatbázisban sorban álló feladatok is beletartoznak) és a
sebességkorlátokat azzal, hogy az elmúlt órában hány kérést utasítottak el,
késleltettek vagy fojtottak. A `GET /api/capacity` ezeket `pools`, illetve
`limits.rates` néven adja vissza (a rögzítőkorlátok a `limits` alatt
maradnak), és a bot `/limits` parancsa (adminoknak) ugyanezt mutatja.

Szándékosan rögzített: a nyelvimodell-feladatok egyenként futnak (a
kapacitáspanel `llm` munkakészlete; a webes felület rövid szövegfordítása
ugyanezt a helyet foglalja, a gyorsítótárból hely nélkül válaszol, és 20
másodperc várakozás után jelzi, hogy a szolgáltató foglalt; a kész feladatok
Telegram-értesítése a hely felszabadítása után megy ki); a kódolási teljesítménymérés egy szálon futtatja az
FFmpeg-et (egy magot mér); a Telegram-diszpécser egyszerre egy választ küld
(a sorrend számít); a stream-kereső kérésenként legfeljebb egy oldal 32 címét, illetve 16 címtártalálatot (a többit kérésre)
ellenőriz; a megőrzés, az élőség-ellenőrzés és a műsorújság HLS-címolvasói
szerverenként, illetve állomásonként egy példányban futnak; a munkamenetek
száma legfeljebb 1000; a sikertelen belépések táblája legfeljebb 2048 címet
és azonosítót tart (ha megtelt, az általa nem ismert címekről érkező
belépéseket 429-cel utasítja el, amíg a bejegyzések az első hibájuk után
egy perccel le nem járnak); a műsorújság egy menete legfeljebb 4
webforrást frissít (vagy `OASA_EPG_PARALLEL`-t, ha az nagyobb), és
forrásonként legfeljebb 15 napi oldalt olvas; az Archive.org feltöltési
sora 5 másodpercenként keres munkát; az `OASA_DOWNLOAD_PARALLEL` által
elutasított letöltés `Retry-After: 5` fejlécet kap; a stream-kereső
legfeljebb 4 tétlen kapcsolatot tart nyitva. Valós szolgáltatásokkal nem
tesztelt: a fojtásokat és az ütemezést csak helyi hamis szerverekkel
teszteltük.

### Rögzítés haladásának figyelése

A worker 30 másodpercenként ellenőrzi azokat az állomásokat, amelyeknek
rögzíteniük kell: ahol a tartós indítási kérés aktív, vagy kérés nélkül
(például `OASA_AUTOSTART` miatt) a folyamat felvevője nincs leállítva.
Ha a legutóbb indexelt szegmens óta eltelt idő meghaladja a szegmenshossz
kétszeresét plusz az `OASA_RECORDING_ALERT_GRACE` idejét (alapértelmezés `2m`,
`1m`–`24h`; így 5 perces szegmensnél 12 perc), az állomás
`stale` állapotú, a `/api/health` `recording_status` mezője `degraded`, és
a naplóban egy sor jelzi az átmenetet. Az indítás utáni első ilyen
időtartam alatt az állapot `waiting`/`starting`. A megszakított futásokból
mentett (`salvaged`) szegmensek nem számítanak haladásnak. A figyelő nem indít újra,
nem állít le és nem módosít felvételt vagy fájlt. A csak címeket gyűjtő állomás
akkor `stale`, ha a címkapcsolatát két perc plusz ugyanennyi ráhagyás óta nem
sikerült igazolni.

Opcionális Telegram-riasztáshoz az `OASA_TELEGRAM_ALERT_CHATS` vesszővel
elválasztott chatazonosítóit kell megadni; mindegyiknek szerepelnie kell az
`OASA_TELEGRAM_CHATS` listában is, és a botnak írhatnia kell oda (privát
chatben a felhasználónak előbb el kell indítania a botot). Átmenetenként
(`stale`, illetve helyreállás) egy üzenet megy, az állomás azonosítójával,
nevével, az utolsó szegmens idejével és a felvevő állapotával, URL és
hibaüzenet nélkül. Sikertelen vagy bizonytalan kézbesítést csak naplóz,
nem ismétel; a riasztás nem tartós sor. Ugyanezek a chatek kapják a
címgyűjtésről, a szabad tárhelyről, a biztonsági mentésekről, a távoli
tárolásról, valamint az adatforgalmi és tárhelykorlátokról szóló
riasztásokat is.

Az `OASA_TELEGRAM_ALERTS` választja ki az elküldött riasztásfajtákat: `recording`
(rögzítés), `titles` (csak címeket gyűjtő állomások), `storage` (szabad tárhely),
`backup` (biztonsági mentés), `offload` (távoli tárolás) és `caps` (korlátok),
vesszővel elválasztva; alapértelmezés szerint mindegyik. A kihagyott fajta csak a
szervernaplóba kerül. Legalább egyet ki kell választani, mert az üres érték az
alapértelmezést jelenti; ha egyet sem kér, hagyja üresen az
`OASA_TELEGRAM_ALERT_CHATS` beállítást.

Korlátok: a jelzés az indexelt szegmenseken alapul, ezért a hangminőséget,
a csendet vagy a szegmenseken belüli rövid kimaradásokat nem észleli, és
legalább egy szegmensnyi késéssel reagál. A grace időszak és a riasztási
állapot csak memóriában él, így minden újraindítás után újrakezdődik; a
worker leállását vagy lefagyását, a gép vagy a hálózat kiesését ez a
folyamat nem tudja jelezni. A `/api/health` bejelentkezést igényel és
`degraded` esetén is HTTP 200-at ad. Tartós üzemhez ezért külső
megfigyelés is szükséges (például systemd `OnFailure=`, a napló
figyelése, vagy a gépen futó, hitelesített ellenőrzés), és a menedzsment
API-t ehhez sem szabad nyilvánossá tenni.

128 kbit/s folyam közel 1,38 GB/nap/adó, 96 kbit/s közel 1,04 GB/nap,
a konténer- és metaadat-többlet nélkül. Hagyjon helyet az exportoknak,
WAL-nak, átmeneti fájloknak és a mentésnek. A kilőtt folyamat után maradt
átmeneti másolatokat (részletek, letöltés, címkézés, FLAC-újraírás, adatbázis-visszaállítás)
a következő indulás törli. A hálózatot és transzkódolási
CPU-t adónként méretezze. Az autentikált `/api/health` adatbázis- és
médiaeszköz-ellenőrzést, Linuxon szabad helyet, valamint a fent leírt
szegmensalapú rögzítési állapotot jelzi; ez sem igazolja a hézagmentes
vagy hallhatóan helyes felvételt. Rendszeresen
ellenőrizze a rögzítő állapotát, naplóit, szabad helyét és a visszaállítást.

### Megőrzés és tárhelyfigyelés

**Tárhelyfigyelés.** A `/api/health` és a webes állapotsor a felvételi
kötet szabad helyét, a beállított minimumot, az elmúlt 24 órában rögzített
(ott véget ért) szegmensek alapján számolt napi mennyiséget és azt mutatja, kb.
hány óra múlva csökken a szabad hely a minimum alá. A minimum az
`OASA_DISK_MIN_FREE` változóval állítható méretként (`20GiB`, `500MB`) vagy
százalékként (`10%`); alapértéke 1 GiB vagy a kötet 5 %-a, amelyik nagyobb.
Az állapot `warning`, ha a becslés `OASA_DISK_WARNING_HOURS` óránál
(alapértelmezés 72, 0–720; a `0` kikapcsolja ezt az előrejelzést) kevesebb, és
`low`, ha a szabad
hely már a minimum alatt van; a küszöbök körüli ingadozás nem vált
állapotot minden ellenőrzéskor. A figyelő a rögzítésfigyeléssel együtt
30 másodpercenként fut, és beállított riasztási chat esetén romlásonként
és helyreálláskor egy Telegram-üzenetet küld, URL és fájlútvonal nélkül.
A figyelő soha nem állítja le a rögzítést és nem töröl semmit.

Szegmens-tárolással és helyi törléssel az előrejelzés a nettó helyi
növekedést használja (az ugyanabban a 24 órában helyben törölt szegmensek
nem számítanak);
lásd [Biztonsági mentés és távoli tárolás](#biztonsági-mentés-és-távoli-tárolás).

**Megőrzés.** Az automatikus törlés alapból ki van kapcsolva, és két
külön lépéssel kapcsolható be:

1. Az állomás szerkesztésekor a „Régebbi helyi példányok automatikus eltávolítása”
   jelölőnégyzettel állomásonként. A megőrzési idő a meglévő „Megőrzés (nap)”
   mező (1–3650); ez a régi adatbázisokban alapból 30, az új állomás űrlapja pedig
   az `OASA_DEFAULT_RETENTION_DAYS` értékével (alapértelmezés 30) indul. Önmagában
   soha nem töröl.
2. Az üzemeltető az `OASA_RETENTION_DELETE=true` beállítással engedélyezi a
   tényleges törlést. Enélkül a worker óránként csak naplózza, mit törölne, a
   webes felület „Megőrzés és tárhely” része és a hitelesített
   `/api/retention` pedig állomásonként előnézetet ad (szegmensszám, méret,
   legrégebbi és legújabb érintett idő, védett szegmensek).

Javasolt sorrend: bekapcsolás az állomásnál, az előnézet és a napló
ellenőrzése, friss mentés, és csak ezután az `OASA_RETENTION_DELETE=true`.

Amikor az `OASA_RETENTION_DELETE=true` be van állítva, a megőrzés
bekapcsolása egy állomásnál, illetve a megőrzési idő lerövidítése
bekapcsolt megőrzés mellett a jelenlegi jelszót kéri (a `POST /api/stations`
és a `POST /api/stations/{id}/settings` a `password` mezőben fogadja); az
állomás-űrlap csak ilyen változtatásnál mutatja a mezőt. A megőrzés
kikapcsolásához, az idő meghosszabbításához vagy az állomás változatlan
mentéséhez nem kell jelszó, és `OASA_RETENTION_DELETE` nélkül egyik
megőrzési változtatáshoz sem, mert ilyenkor semmi nem törlődik. A hibás
jelszavakat a rendszer ugyanúgy számolja, mint minden más jelszavas
megerősítésnél: egy percen belül öt hiba a perc végéig zárolja az
ellenőrzést az adott felhasználónál.

Az első futás a worker indulása után 2 perccel, utána óránként történik.
Csak a megőrzési időnél régebben befejezett, erősen ellenőrzött távoli
másolattal rendelkező lezárt helyi szegmensek jelöltek. Eltávolítás előtt az
OASA újra kiszámítja a helyi SHA-256 értéket, majd letölti és ellenőrzi a
távoli objektumot is; ez kérés- és adatforgalmi költséggel járhat. A távoli
példány és a szegmens indexe megmarad. Az előnézet külön jelzi az
ellenőrizhető és a megfelelő távoli másolatra váró szegmenseket; az
ellenőrzés még sikertelen lehet. Megmaradnak:

- a szegmensek, amelyekhez bármilyen Archive.org szegmensfeltöltési feladat
  tartozik;
- a szegmensek, amelyekhez befejezetlen vagy gyengén ellenőrzött privát
  másolat vagy kiszervezés tartozik;
- a még nem kész (`pending`, `running`) részletexportok és a még nem kész
  átiratfeladatok időtartományába eső szegmensek;
- azok az indexsorok, amelyek fájlja hiányzik (például leválasztott kötet
  miatt), vagy a felvételi könyvtáron kívül van; ezeket az előnézet külön
  jelzi.

Az eltávolítás a távoli tárolás tartós eltávolítási állapotát használja, és
újra ellenőrzi a szabályt, a másolatot és az aktív feladatokat; a megszakadt
eltávolítás biztonságosan helyreáll. A címnaplók, futáskönyvtárak,
`segments.csv`, `run.json` és a nem indexelt megszakított eredetik
megmaradnak. A kész részletek külön fájlok.

Korlátok: a megőrzés csak az indexelt sorok alapján dönt; nem indexelt vagy
a régi alkalmazás által máshová írt fájlokat nem töröl. Megfelelő távoli
másolat nélkül a helyi példány megmarad; privát másolatok, Archive.org
feltöltések és összeállított napok nem bizonyítják a szegmens azonosságát.
Kevés tárhely esetén
sincs vészhelyzeti törlés, és a tárhelybecslés nem számol a megőrzés által
később felszabadított hellyel. A lemez megtelhet, a felvétel leállhat.
Archive.org-ra feltöltött példány
a helyi törléstől függetlenül nyilvános marad.

**Frissítés és helyreállítás:** a régi megszakadt `retention`, `cap` vagy
`daily` automatikus fájltörlésekhez nincs másolatbizonyíték, ezért nem
folytatódnak. A szegmenssor már hiányozhat: kézi javítás előtt SQLite-tudatos
mentésen vizsgálja meg a `go_retention_deletions` tábla `file_removed=0`
sorait, a fájlokat és a mentéseket. A függő automatikus távoli törlések a
`go_offload_remote_deletions` táblában szintén várnak; kézi beavatkozás
előtt vizsgálja meg az objektumokat és függőségeiket. A `/api/retention`
és az előnézet mutatja a számukat; a korábbi teljes fájltörlések számai
nem tartalmazzák az új helyi eltávolításokat. Ne váltson vissza régebbi
verzióra ezzel az adatbázissal: folytathatja a törléseket, vagy végleg
törölheti a távoli példányokat. Frissítés és visszaállás előtt külön
tesztelt mentés szükséges. Egy célhelyprefixet csak egy OASA használjon.

Az Archívumkezelésből indított kézi törlések ugyanígy, `manual` okkal
történnek, és beleszámítanak a felszabadított helybe; a másik állomáshoz
áthelyezett felvételek nem. Lásd:
[Az archívum kezelése](#az-archívum-kezelése-átnevezés-törlés-áthelyezés).

### Adatforgalmi és tárhelykorlátok

Kemény korlátok arra, mennyit tárol és mennyi adatot mozgat az OASA, hogy egy
ingyenes keret (például a Cloudflare R2: 10 GB-hónap tárolás, havi 1 millió A
osztályú és 10 millió B osztályú művelet), egy forgalomarányos szervercsomag
vagy egy kis lemez véletlenül se teljen túl. Minden korlát ki van kapcsolva,
amíg be nem állítja. A beállítások „Adatforgalmi és tárhelykorlátok”
csoportjában és a webes felület **Adatforgalom és tárhely** paneljén
találhatók; a panel minden korláthoz mérőt mutat, a fejlécben pedig kis mérő
jelenik meg, ha bármelyik korlát 80% fölé ér. A panel űrlapja (adminoknak)
elmenti a korlátokat, és azonnal érvénybe lépteti őket, „Alkalmazás” nélkül.
Egy korlát emeléséhez nem kell jelszó; a `delete-oldest` bekapcsolásához vagy
egy `delete-oldest` műveletű korlát csökkentéséhez meg kell adnia a jelenlegi
jelszavát. A beállítások oldala ezeket a beállításokat csak mutatja, az űrlapra
vezető hivatkozással. A `POST /api/settings` ugyanezt a szabályt követi: a művelet
beállítása a többi védett beállításhoz hasonlóan védett, és az
`OASA_STORAGE_CAP` csökkentése `delete-oldest` művelet mellett ott is
jelszót kér; a korlát emeléséhez vagy törléséhez nem kell.

**Helyi tárhely.** Az `OASA_STORAGE_CAP` (pl. `50GiB`) az `OASA_STORAGE`
alatti összes adatot korlátozza; egy állomásnak saját korlátja is lehet. A
méretet az adatkönyvtár 10 percenkénti (korlát közelében percenkénti, és
művelet futtatása előtt mindig megismételt) bejárása és a bejárás óta
indexelt helyi szegmensek mérete adja, típusonként
kimutatva: felvételek, címnaplók, részletek és exportok, napi fájlok és
indexek, biztonsági mentések, Műsorújság, adatbázis és egyéb fájlok. 100%-nál
lefut a művelet (`OASA_STORAGE_CAP_ACTION`, vagy az állomás saját beállítása):

- `stop` (alapértelmezés): az új felvételeket és részleteket a rendszer
  elutasítja, a korlát fölötti rögzítők szabályosan leállnak; semmi sem
  törlődik. A rögzítési szándék megmarad, így amint lesz hely, vagy a
  korlátot megemelik, újraindulnak. Az az állomás, amelynél csak az „Indítás
  szerverindításkor” volt bejelölve, ekkor mentett indítási kérést kap, így
  az is újraindul; ha azt szeretné, hogy ne induljon el, állítsa le kézzel.
- `delete-oldest`: a legrégebbi megfelelő helyi szegmensek eltávolítása a
  távoli másolat visszaellenőrzése után, amíg a használat a korlát 99%-a alá
  nem csökken. A távoli példány és az index megmarad. Az
  `OASA_RETENTION_DELETE=true` beállítás szükséges hozzá.
  Amit a megőrzés megtart, azt ez is megtartja, és napi archiválási szabállyal
  rendelkező állomásnál a szegmens által érintett minden UTC-nap állapota
  állapota `verified` vagy `updating` kell legyen, az igazolt elrendezéseknek
  le kell fedniük a teljes szegmenst, és minden legújabb napi fájlhoz erős
  másolat-ellenőrzést kell nyilvántartani az aktuálisan kiválasztott
  célhelyeken. Ezt a rendszer eltávolítás előtt újra ellenőrzi. A származás
  rögzítése előtti vagy utólag rekonstruált elrendezések, valamint a helyi
  törlés után már nem megkülönböztethető nyilvános ellenőrzésű fájlok
  megmaradnak; ezért a korlát nem mindig szabadít fel elég helyet. A napi
  másolatokat ilyenkor nem olvassa vissza újra, így meglétüket ez nem
  bizonyítja; a külön, bájtazonos távoli másolat visszaellenőrzése továbbra
  is szükséges. Ha a
  megfelelő példányok becsült mérete nem elég a célhoz, semmit sem távolít
  el, és `stop`-ként viselkedik. Futás közbeni ellenőrzési hiba vagy
  szabályváltozás részleges eltávolítást is okozhat; ha ez nem szabadít fel
  elég helyet, szintén `stop`-ként viselkedik.
- `offload`: a legrégebbi szegmensek a távoli tárolás célhelyére kerülnek a
  sorba (lásd [Szegmensek távoli tárolása](#szegmensek-távoli-tárolása)), és
  helyi példányuk akkor törlődik, amikor ott ellenőrzőösszeggel igazolták őket.
  A rögzítés folytatódik, amíg kerülnek újabb szegmensek a sorba, illetve a
  korlát 105%-áig addig is, amíg a sorban álló feltöltések elég helyet fognak
  felszabadítani. A célhely korlátja miatt visszatartott vagy háromszor
  meghiúsult feltöltés nem számít bele. Egyébként, és beállított távoli
  tárolás nélkül, `stop`-ként viselkedik.

Induláskor a `delete-oldest` és az `offload` nem szabadít fel helyet a
rögzítők indítása előtt, mert a másolatok visszaolvasása sokáig tarthat: ezt
az első ellenőrzés végzi el közvetlenül az indulás után, és leállítja a
rögzítőket, ha nem tud elég helyet felszabadítani.

Az `OASA_DISK_MIN_FREE` továbbra is külön szabadhely-védelem.

**Célhelyek.** S3-hoz (R2-höz is) és FTP-hez: `OASA_S3_MAX_STORED_BYTES`,
`OASA_S3_MAX_CLASS_A_PER_MONTH`, `OASA_S3_MAX_CLASS_B_PER_MONTH`,
`OASA_S3_MAX_UPLOAD_BYTES_PER_MONTH`, `OASA_FTP_MAX_STORED_BYTES` és
`OASA_FTP_MAX_UPLOAD_BYTES_PER_MONTH`. A feltöltések, listázások és
többrészes hívások A osztályúnak, a HEAD és GET kérések B osztályúnak
számítanak; a törlés ingyenes. Az `OASA_S3_CAP_PRESET=r2-free`
előbeállítás 9 GB tárolt adatot, 900 000 A és 9 000 000 B osztályú műveletet
állít be; a panel `*.r2.cloudflarestorage.com` címekhez javasolja, és a
normál tárolási osztályon kívül mindent elutasít (az Infrequent Access sosem
használatos). A kifejezetten megadott értékek felülírják.

Az OASA a saját kéréseit és bájtjait célhelyenként és naptári hónaponként
számolja (UTC, nullázás minden hónap 1-jén), a tárolt bájtokat pedig a saját
nyilvántartásából (privát másolatok, távoli tárolásba került szegmensek és
megtartott távoli példányaik, biztonsági mentések). Az
`OASA_S3_RECONCILE=true` beállítással naponta legfeljebb egyszer kilistázza a
tárolót a saját névelőtagja alatt, és hozzáadja a nem általa tárolt
objektumok bájtjait; maga a listázás A osztályú műveletnek számít. Az
előtagon kívüli objektumokat nem látja.

Minden feltöltés előtt a sor ellenőrzi, hogy a teljes feltöltés (egy PUT,
vagy 128 MiB fölött a többrészes hívások) és az ellenőrzése belefér-e minden
korlátba; elküldés előtt minden kérést külön is ellenőriz. A futó és a legutóbbi
ellenőrzés óta befejezett feltöltések is beleszámítanak. A korlátot átlépő
munka visszatartásra kerül, nem hibásra: a másolatok és a távoli tárolás
feltöltései „Visszatartva: egy használati korlát elérve” állapotban
várakoznak (kísérletnek nem számít), és 5 percenként újra ellenőrződnek, így
egy korlát emelése után folytatódnak, ahogy a következő havi nullázás után
is. A feltöltési áttekintés okként a „használati korlát elérve” szöveget
mutatja. A másolatok törlése azonnal helyet szabadít fel. Az
adatbázis-mentéseket a rendszer kérésenként elutasítja, ha egy korlát már
betelt, de méretüket előre nem ellenőrzi.

**Adatforgalom.** Az `OASA_DATA_CAP_IN` a havonta fogadott bájtokat
korlátozza: streamek (a rögzítők haladása, a címkapcsolatok), a
streamkereső, az Icecast-figyelő, a Műsorújság és a célhelyekről való
letöltések; az `OASA_DATA_CAP_OUT` a küldött bájtokat: S3-, FTP- és
Archive.org-feltöltések, minden webes válasz és letöltés, valamint a
Telegramon küldött dokumentumok. Egy állomásnak saját havi bejövő korlátja
is lehet. A hónap az `OASA_DATA_CAP_RESET_DAY` napon kezdődik (1–28, 00:00
UTC), a forgalomarányos szervercsomagokhoz igazodva; a nap módosítása új
számlálást indít. A számlálók a memóriában vannak, és percenként, valamint
leálláskor a `go_usage_counters` táblába íródnak.

A bejövő korlát 100%-ánál nem indul új rögzítő; `OASA_DATA_CAP_ENFORCE=stop`
esetén (alapértelmezés: `warn`) a futó rögzítők is leállnak. A kimenő korlát
100%-ánál a feltöltések (az Archive.org is, „adatkorlát elérve” sorbeli
okkal) várakoznak, a Telegram fájl helyett hivatkozást küld, az 1 MiB-nál
nagyobb válaszokat pedig a rendszer HTTP 507-tel és érthető üzenettel
elutasítja; a kisebb API-válaszok továbbra is működnek, így a felület
használható marad. Az ismeretlen hosszúságú válasz 1 MiB után megszakad.

**Figyelmeztetések.** Minden korlát 80, 95 és 100%-ánál figyelmeztetés megy a
naplóba, a Telegram riasztási chatjeibe (`OASA_TELEGRAM_ALERT_CHATS`) és a
webes felület állapotsorába, korlátonként, küszöbönként és hónaponként
egyszer (egy tárhelykorlát akkor figyelmeztet újra, ha előbb 80% alá
csökkent). A kapacitáspanel „Adatforgalmi és tárhelykorlátok által
visszatartva” néven mutatja az elmúlt órában visszatartott műveleteket.

**Workers AI Neuronok.** A panel és a `/usage` a Workers AI napi
Neuron-keretét (`OASA_WORKERS_AI_DAILY_NEURONS`) is mutatja, amelyen az átírás
és a nyelvi modellek osztoznak.

**API és Telegram.** A `GET /api/usage` minden bejelentkezett felhasználónak
az összesítéseket, adminoknak az állomásokat, a típusokat és a célhelyek
részleteit is megadja; a `POST /api/usage/caps` (admin) menti a korlátokat. A
Telegram `/usage` parancsa az összefoglalót, adminoknak célhelyenként is
mutatja. A konfigurációs export tartalmazza a beállításokat és
állomásonként a korlátokat (`station_options.<slug>.caps`).

Korlátok: a számlálás az OASA saját számítása, és kissé eltérhet a
szolgáltató számlájától (újrapróbált kérések, szolgáltatói életciklus-
szabályok, az előtagon kívüli objektumok); hagyjon tartalékot, ahogy az
`r2-free` előbeállítás is teszi. A korlátok csak hamis S3- és FTP-szerverekkel
vannak tesztelve, valódi Cloudflare R2, AWS vagy forgalomarányos csomag
ellen nem. Az átkódoló rögzítők bejövő forgalmát a mért forrás-bitrátából
becsüli.
