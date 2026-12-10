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
   útvonalakkal, a nyelvvel (`--language en|hu`) és
   `OASA_SECURE_COOKIES=false` értékkel. Új, üres adattárhoz 16 karakteres
   adminisztrátor-azonosítót és 24 karakteres jelszót generál, beírja a
   fájlba és egyszer megmutatja. Meglévő adatbázisnál (például
   átköltöztetettnél) nem generál adminisztrátort.
6. A [deploy/oasa.service](../deploy/oasa.service) alapján a választott
   útvonalakkal és felhasználóval megírja az
   `/etc/systemd/system/oasa.service` egységet (megerősítve:
   `NoNewPrivileges`, `ProtectSystem=strict`, `ProtectHome`, írás csak az
   adattárba), engedélyezi és elindítja (`--no-start` esetén nem), és
   megvárja, hogy válaszoljon a figyelési címen.

Újrafuttatva frissít: a programot és az egységet lecseréli és újraindítja a
szolgáltatást; az adattár és a beállítások változatlanok maradnak. Az
eltávolítás a felvételeket, az adatbázist és a beállításokat sosem törli,
csak kiírja az útvonalukat. Kapcsolók: `--prefix`, `--data-dir`,
`--config-dir`, `--user`, `--listen` (csak loopback), `--language`,
`--binary`, `--install-deps`, `--no-start`, `--dry-run`, `--root KÖNYVTÁR`
(telepítés egy könyvtárba felhasználó, tulajdonos és systemd változtatása
nélkül, csomagoláshoz és tesztekhez) és `-y`.

Az első bejelentkezés után változtassa meg a jelszót a felületen, és törölje
az `OASA_ADMIN_ID` és `OASA_ADMIN_PASSWORD` sorokat a beállításokból. A
felület csak a szerveren érhető el; használjon SSH-alagutat
(`ssh -L 8000:127.0.0.1:8000 szerver`) vagy HTTPS reverse proxyt (ekkor
`OASA_SECURE_COOKIES=true`). További beállítások az `/etc/oasa/oasa.env`
fájlba kerülnek, utána `sudo systemctl restart oasa`.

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

### Nyelv

A webes felület, a Telegram-bot és az üzemeltetői riasztások alapértelmezett
nyelve az angol. Az `OASA_LANGUAGE=hu` beállítás mindháromnál a magyart teszi
alapértelmezetté. A webes felület fejlécében minden felhasználó maga is
válthat nyelvet; a választást csak az adott böngésző jegyzi meg. Az API
hibaüzenetei mindig angolok (a webes felület fordítja le őket
megjelenítéskor), és a szervernapló is angol marad. A korábban mentett
adatok megtartják eredeti nyelvüket: például egy korábbi verzió által
tárolt hibaüzenet magyar marad.

### Beállítások oldal

Az adminok minden futásidejű beállítást a **Beállítások → Összes beállítás**
alatt találnak, csoportosítva, a forrásukkal együtt: itt mentve,
környezetből vagy alapértelmezés. Az itt mentett érték felülírja a környezetet
(`oasa.env`); az „Alapértelmezés” vagy „Környezeti érték” törli a mentett
értéket. Mentéskor a teljes beállítást ugyanazokkal a szabályokkal
ellenőrizzük, mint induláskor; az **Alkalmazás** ezután folyamaton belül
újraindítja a workert (a felvételek néhány másodpercre megállnak, majd
folytatódnak; a bejelentkezés megmarad). Ha a mentett értékekkel az indulás
valaha sikertelen, a worker csak a környezettel indul, és az oldal megmutatja
az okát.

- A 🔒 jelű beállításokhoz (figyelési cím, biztonságos sütik,
  programútvonalak, törlés, privát hálózati stream-keresés, külső átírás,
  minden hitelesítő adat és a Telegram hozzáférési listák) a jelenlegi jelszó
  kell.
- A titkok (bot token, Archive.org kulcsok, API kulcsok, közös titkok) csak
  írhatók: az oldal csak azt mutatja, be vannak-e állítva. A mentett értékek,
  a titkokat is beleértve, az adatkönyvtár adatbázisában vannak; ennek
  megfelelően védje azt és a mentéseit.
- Az `OASA_STORAGE`, az első adminisztrátor és az `OASA_LOCKED_SETTINGS` csak
  a környezetből jön. Az `OASA_LOCKED_SETTINGS` (vesszővel elválasztott
  kulcsok) a környezethez köti a megadott beállításokat, pl. felügyelt
  telepítésekben.

### Telegram: polling, webhook vagy serverless

Az `OASA_TELEGRAM_MODE=polling` mellett a worker maga kéri le a frissítéseket
(`getUpdates`): nem kell nyilvános cím, reverse proxy vagy webhook, és egy
frissítést csak a sorba kerülése után igazolunk a Telegramnak. `webhook`
módban (alapértelmezés, mint eddig) a Telegram az
`OASA_TELEGRAM_WEBHOOK_URL` vagy az `OASA_PUBLIC_URL` + `/telegram/webhook`
címet hívja, ami lehet ez a szerver reverse proxy mögött, a hibrid előtér vagy
egy serverless továbbító ([deploy/serverless](../deploy/serverless/README.md):
Cloudflare Workers, Vercel, Netlify, AWS Lambda, DigitalOcean Functions,
Google Cloud és Telegram Serverless). A Beállítások → Telegram rész mutatja a
bot és a webhook állapotát, regisztrálja a webhookot és tesztriasztást küld.

### Felhős konténerek

A [deploy/cloud](../deploy/cloud/README.md) leírja az OASA futtatását Google
Cloud Runon vagy DigitalOcean App Platformon a `Dockerfile.cloud` képpel: egy
mindig futó példány, Telegram-központú beállítás környezeti attribútumokkal,
`OASA_STATIONS`-ben megadott állomások, valamint költséghatékony, Archive.org
alapú archiválás tartós tárhely nélküli konténerekhez.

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

## Idővonal, rögzítés és megosztás

A felvétel egyedi futáskönyvtárba kerül, a lezárt FFmpeg-szegmenseket
ellenőrzés után indexeli. A médiaóra és a megfigyelt UTC közti eltérés vagy
hiányos helyreállítás esetén egyes fájlok index nélkül maradhatnak;
ellenőrizze a kiszolgálónaplót és a felület állapotát. Az időpontok becsült
beérkezési időt jelentenek, nem hiteles adásidőt. Szüneten át nem lehet
részletet exportálni; egy export legfeljebb 12 óra és 256 szegmens lehet.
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
  állomáslistában (a név után „ · Europe/Budapest”);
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

Az Archívum rész „Idők megjelenítése és megadása” választója böngészőnként
vált az állomásidő és az UTC között; a választást csak az adott böngésző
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

Kiválasztott nappal az **Idővonal betöltése** után az Archívum részben egy
napsáv jelenik meg a szegmenslista fölött (a lista most a **Szegmenslista**
alá van összecsukva). A sávot maga az oldal rajzolja SVG-ként, külső
könyvtár nélkül.

Amit mutat:

| Sáv / jel | Jelentés |
| --- | --- |
| Tömör kék | Rögzített hang |
| Átlós csíkok | Mentett felvétel (egy megszakadt futás vége) |
| Sraffozott szürke | Kimaradás: nem készült felvétel |
| Világoskék | Még rögzítés alatt, még nincs indexelve; még nem játszható le |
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
másodpercekre kiterjesztve (az átiratmezők egész másodpercet fogadnak); a
hosszabb kijelölés ezt nem változtatja, és ezt jelzi is. A részlet idejének
kézi módosítása vagy a címlista Kezdet/Vég gombja a sávon is áthelyezi a
kijelölést. A kimaradáson átnyúló vagy 12 óránál hosszabb kijelölés a sávon
megengedett, de jelölve van: ilyen részletet a szerver elutasít.

A sáv idői ugyanabban a zónában látszanak, mint az oldal többi része: az
állomás időzónájában, vagy UTC-ben, ha **Az idők megjelenítése és megadása**
UTC-re van állítva. Maga a nap mindig az UTC-nap. Amíg a kiválasztott nap
még tart és a lap látható, a sáv 60 másodpercenként újratölt. Minden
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
  azt ellenőrzi.
- **Keresés címtárakban**: a nevet elküldi a radio-browser.info nyilvános
  API-jának és az rcast.net keresőjének. Az FMSTREAM és a Streaming Radio
  Directories lista csak hivatkozásként jelenik meg, a saját böngészőben
  nyílik meg; ezeket a program nem olvassa (az FMSTREAM a címeket saját
  szkriptből tölti, nem az oldalba írja).

Minden jelöltből legfeljebb 256 KiB-ot, kb. 4 másodpercnyi adatot olvas, és
az ffprobe hálózati hozzáférés nélkül, csak a letöltött bájtokból állapítja
meg a kodeket, bitrátát, csatornaszámot és mintavételt. Élőnek számít a cím,
ha ICY fejlécet küld vagy nincs megadott hossza; a véges fájl (például
podcast) figyelmeztetést kap. Az oldal címével egyező nevű stream kerül
előre, így a több csatornát felsoroló műsorszolgáltatói oldalon a saját adó
áll az első helyen.

Biztonság: csak admin indíthatja, egyszerre egy keresés fut, és semmit nem
ment. A loopback, privát, link-local és egyéb nem nyilvános címeket
feloldás után és átirányításkor is elutasítja, így a kereső nem használható
belső szolgáltatások elérésére. Helyi hálózati adóhoz
`OASA_STREAM_FINDER_ALLOW_PRIVATE=true` engedélyezi ezeket; ezt csak
megbízható adminisztrátorok mellett kapcsolja be. A `OASA_STREAM_DIRECTORIES`
értéke `radio-browser`, `rcast`, ezek vesszővel elválasztva, vagy `none`
(alapértelmezés: mindkettő); `OASA_STREAM_FINDER=false` az egész funkciót
kikapcsolja. A régi SHOUTcast `ICY 200 OK` válaszokat is kezeli. Ha az űrlap
User-Agent mezője ki van töltve, az átvizsgálás ezt küldi az állomásoldalnak,
a lejátszóknak és szkripteknek és minden jelölt streamnek (lásd
[Egyedi User-Agent](#egyedi-user-agent)), a radio-browser.info és az rcast.net
API-jának azonban soha.

Korlátok: JavaScriptből később betöltött címeket nem lát (ilyenkor a
címtárak segíthetnek); legfeljebb 12 jelöltet ellenőriz; a „működik” csak az
ellenőrzés pillanatára igaz; a címtárak adatai harmadik féltől származnak, és
a talált stream rögzítésének jogszerűségét az üzemeltetőnek kell megítélnie.
Érvénytelen fejlécet (például vezérlőkaraktert) küldő szerver jelöltje
hibásként jelenik meg.

### Kiegészítő streamek állomásonként

A különböző állomások mindig egyszerre, külön rögzítővel rögzítenek. Egy
állomás saját streamjei közül is rögzíthet többet párhuzamosan, például az
MP3 és AAC változatot vagy a fő és a tartalék szervert: fő állomás
szerkesztésekor a „Kiegészítő stream” mezők (címke, URL, profil) adnak hozzá
egyet, a stream-kereső találatai pedig „Hozzáadás kiegészítő streamként”
gombot kínálnak.

A kiegészítő stream külön állomássorként tárolódik (`<azonosító>-<címke>`,
„Állomás (címke)” néven; a nem kötelező „Kiegészítő stream mappaneve” mező,
az API-ban `slug`, más, egyedi mappanevet választ betűkből, számjegyekből,
`-` és `_` jelekből), a fő állomáshoz kapcsolva, saját rögzítővel,
idővonallal, metaadatokkal, profillal, napi archívum-szabállyal és
megőrzéssel. Hozzáadáskor a fő állomás szegmenshosszát, megőrzését és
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
stream-ellenőrzése használja. A radio-browser.info és az rcast.net címtár-API
soha nem kapja meg; ezek mindig a kereső saját, leíró nevét kapják.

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

### Formátumválasztás

Minden indításkor és újracsatlakozáskor az ffprobe külön kapcsolaton
megvizsgálja a forrást (kodek, bitráta, csatornaszám, mintavétel), az
eredményt és a választott kódolást az állomáslista „Forrás” sora és az
`/api/stations` `source` mezője mutatja. Élő adásnál a bitráta gyakran
nem ismert; ilyenkor a döntés óvatos (másolás, illetve alapértelmezett
Opus-bitráta). A profil csak leállított állomáson módosítható.
Az új állomás változatlanul másolja a streamet (az állomásűrlapon „Eredeti
másolása (bitre azonos)”, ugyanaz, mint a `copy` profil), amíg más profilt
nem választanak.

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
indexelő a FLAC (és az ADTS AAC) szegmensek hosszát a hangcsomagok hosszának
összegeként méri. Ezeknél a formátumoknál a mért hossz elsőbbséget élvez a
szegmenslistával szemben: a fesztávjánál kevesebb hangot tartalmazó fájl nem
nyúlik rá a teljes fesztávra, a futás első szegmensét pedig – amelyet az
FFmpeg akkor is 0-tól listáz, ha az első csomagja később kezdődik (láncolt
Ogg-folyam közepére csatlakozva) – a fesztávja végéhez igazítja.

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
  idővonalból.

A mentett szegmensek az idővonalon `salvaged` jelölést kapnak, lejátszhatók
és kivághatók, de nem számítanak igazoltan lezártnak, ezért eredeti
szegmensként nem tehetők közzé. Időzítésük legfeljebb 2 másodperccel
nyúlhat túl az utolsó tartósan mentett médiaidőn; ha ennél tovább tartana,
vagy nincs mentett időhorgony, a rögzítő nem indexeli találgatással.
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
ezután (a helyreállítás sem) vizsgálja újra, hacsak a fájl nem változik, az
idővonal (`unindexable` a `/api/timeshift/timeline` válaszában, sorok a
szegmenstáblázatban) pedig mutatja az idejét, a fájlt és az okot. Egy futás
végén (leállítás, folyam vége, újracsatlakozás) a végső indexelést és mentést
zárolt adatbázis esetén kb. 15 másodpercig újrapróbálja, és az SQLite
tranzakciók `IMMEDIATE` módban indulnak, így a zárolás miatt várnak, nem
hibáznak. Induláskor a helyreállítás minden olyan szegmenst indexel, amelyet
egy korábbi futás indexeletlenül hagyott; a már véglegesített, változatlan
szegmenseket kihagyja.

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
metaadat-lefedettségen belül jelenik meg. HLS timed ID3 és külső felismerés
nincs megvalósítva; sok adó egyáltalán nem szolgáltat címet. A nyers cím
és a felismerhető előadó/cím a naplóban marad. A részlet megosztási linkje
lejáró bearer titok: bárki letöltheti, aki megszerzi. Ne ossza meg
bizalmas tartalomhoz jogosulatlanokkal.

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
A feldolgozás egyszerre egy feladaton fut, de közben CPU-t vesz el a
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
nem fogad el. Újraindítás vagy leállítás után a külső feladat nem
folytatódik magától (`interrupted`), mert a folytatás ismét elküldi a
hangot; a helyi feladat automatikusan folytatódik.

Korlátok: a felismerés hibázhat, különösen zene, átfedő beszéd, gyenge
minőség vagy ritka nevek esetén; az időbélyegek a szegmensekéhez hasonlóan
becslések. A 10 perces részek határán egy szó kettéválhat. Hézagot
tartalmazó tartomány nem írható át (a hézag két oldalát külön kell kérni).
A sorban legfeljebb 20 várakozó vagy futó feladat lehet. Az átiratok az
SQLite adatbázisban vannak, a mentés része; tartalmuk ugyanolyan
bizalmas, mint a hangé.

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

A webes felület „Napi archívum” része az állomás minden lezárult UTC-napját
egy fájlba és egy jegyzetfájlba archiválja. Archive.org nélkül is működik; a
feltöltés állomásonként választható többlet.

- **Mikor:** egy nap a vége és egy türelmi idő letelte után kerül sorra
  (`OASA_ARCHIVE_DAILY_GRACE`, alapértelmezés `2h`, legfeljebb `48h`), így a
  késő szegmensek és a helyreállítás már lezárultak. Egy menetben legfeljebb
  31 nap kerül ütemezésre a szabály „Első nap (UTC)” értékétől; a lemaradást
  napról napra dolgozza fel.
- **Fájl:** a nap szegmensei időrendben FLAC-ba (a rögzített hang
  veszteségmentes kódolása) vagy változatlan kodekkel („original”) kerülnek
  egymás után; utóbbinál a napi határokon és az átfedő szegmensek között a
  vágás keretpontosságú, kb. ±26 ms. A FLAC felvételek mindig FLAC-on át,
  veszteségmentesen kerülnek összefűzésre. A többféle formátumú felvételt
  tartalmazó nap csak FLAC-ként fűzhető össze.
- **Hézagok:** semmit nem töltünk ki csenddel; a következő rögzített rész
  közvetlenül következik. Minden hézag szerepel UTC kezdetével és végével,
  hosszával és a fájlbeli helyével. A felvétel nélküli nap állapota `empty`.
- **Jegyzet és leírás:** a jegyzetfájl (`…-notes.txt`) tartalmazza a
  lefedettséget, a fájlformátumot, a forrást és a kódolást, minden hézagot és
  minden megfigyelt címet UTC idővel és fájlbeli helyével (a hézag alatti
  címek „not recorded” jelölést kapnak). Az Archive.org elem HTML leírást kap
  ugyanazzal az összefoglalóval, az első 20 hézaggal és annyi címmel, amennyi
  8000 bájtba fér, valamint a dátumot és a „radio”, „radio recording” és az
  állomásnév tárgyszavakat. Nem UTC időzónájú állomásnál minden hézag és cím
  állomásidőben is szerepel (az UTC-eltolással, és `+1d`/`-1d` jelöléssel, ha
  másik naptári napra esik), a leírás pedig megadja az UTC-nap kezdetét és
  végét állomásidőben. Ha a hely meg van adva, mindkettő `Location:` sort, az
  elem pedig `coverage` és `station-*` metaadatot kap. A hely nélküli
  UTC-s állomásoknál semmi sem változik.
- **Feltöltés:** a „Minden nap feltöltése az Archive.org-ra is (nyilvános)”
  beállítással minden nap a **nyilvános** `ELŐTAG-ÉÉÉÉHHNN` elembe kerül, és
  mindkét fájl ugyanazon a soron és ellenőrzésen (méret és MD5 a nyilvános
  metaadatokban) megy át, mint a többi feltöltés. Bekapcsolásához
  Archive.org kulcsok és jognyilatkozat kell; ezt a megerősítés idejével
  tároljuk, és minden mentésnél újra meg kell adni, ha a feltöltés be van
  kapcsolva.
- **Helyi példányok:** a napi archívum a felvételeket sosem módosítja és nem
  törli; a megőrzési szabályok továbbra is érvényesek. A megőrzés a nap
  összeállításáig megtartja a nap felvételeit. Az összeállított napi fájlok az
  `exports/daily/<állomás>/` könyvtárban maradnak és a webes felületről
  letölthetők; „A napi fájlok törlése, miután az Archive.org igazolta őket”
  beállítással mindkét fájl igazolása után törlődnek.
- **Állapotok:** `pending`, `rendering`, `local` (kész, nincs feltöltve),
  `uploading`, `verified`, `empty`, `failed` és `skipped`. A sikertelen, üres
  vagy kihagyott nap újrapróbálható; a várakozó vagy sikertelen nap kihagyható.

Korlátok: egy 128 kbit/s-os MP3 állomás egy napja változatlanul kb. 1,4 GB,
FLAC-ként viszont nagyjából 8–10 GB, mert a FLAC a dekódolt 44,1 kHz-es
sztereó hangot tárolja veszteségmentesen; veszteséges forrásnál ez többszörös
méret minőségjavulás nélkül. Veszteséges adóknál a „Rögzített kodek,
változatlanul” a takarékos választás; a FLAC veszteségmentes vagy
tömörítetlen forráshoz való. Ennek megfelelően tervezze a tárhelyet és a
feltöltési mennyiséget. Az összeállítás egyszer dekódolja a
teljes napot. Fejlesztés közben valódi napi Archive.org feltöltés nem
történt.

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
`/timeline ID [ÉÉÉÉ-HH-NN]`, `/jobs`,
`/start_recording ID`, `/stop_recording ID`, `/clip ID KEZDET VÉG` (MP3
192k), azonos argumentumokkal a `/clip_opus`, `/clip_flac` és `/clip_copy`
(Opus 96k, FLAC, illetve az eredeti formátum újrakódolás nélkül; a
`/clip_mp3` ugyanaz, mint a `/clip`), valamint `/share FELADAT` a kész
részlethez. A bot mindig az alapértelmezett bitrátát, csatornaszámot és
mintavételt használja; más beállításhoz a webes felületet használja. A `/clip` és a `/transcribe`
KEZDET és VÉG értéke lehet eltolás nélküli állomásidő (`2026-03-01T14:00`, a
másodperc elhagyható) vagy `Z`-vel, illetve eltolással megadott RFC3339 idő;
a két időnek azonos formájúnak kell lennie. A `/history` és az `/archives`
állomásidőt és UTC-t mutat, a `/now` azt is, mióta szól az aktuális cím, a
`/stations` pedig az állomások helyét.
Az utóbbi négy parancs adminjogot igényel. A műsorlista és archívum
parancs opcionális oldalszámot és navigációs gombokat is támogat.
A `/timeline` egy UTC-nap felvételi lefedettségét mutatja két, 12 órás
cellasorban (█ rögzítve, ▒ részben, ░ kevés, · semmi), a rögzített
összidőt, a mentett részek számát és legfeljebb 10 kimaradást (UTC), valamint
az `OASA_PUBLIC_URL` beállításakor egy linket a nap webes nézetére; nap
nélkül a mai napot mutatja mostanáig. Csak olvas, és minden engedélyezett
felhasználó használhatja. Közvetlen
hangküldés, a rögzítésfigyelésen kívüli értesítések és Archive.org-közzététel
a botban még nincs; a `/share` 24 órás letöltési linket ad. A létrehozás és megosztás nem azonos a nyilvános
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
sávszélességük (a vizsgált forrásbitráták) és mennyit írnak másodpercenként,
rögzítőnként és összesen, valamint a gép mért Opus-sebességét. A CPU-t minden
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
másodpercenként újrapróbálja, így a kapacitás felszabadulásakor elindul. A
futó felvételt korlát miatt sosem állítjuk le, és a futó rögzítő
újracsatlakozását sem korlátozzuk. A CPU-érték mért, nem előrejelzett: a még
csatlakozó rögzítők mellett induló újabb rögzítő egy ideig a korlát fölé
viheti az összeget. A kódolási erőfeszítés (lásd formátumválasztás) ettől
függetlenül a magok negyede alatt tartja a tervezett kódolási terhelést.

### Rögzítés haladásának figyelése

A worker 30 másodpercenként ellenőrzi azokat az állomásokat, amelyeknek
rögzíteniük kell: ahol a tartós indítási kérés aktív, vagy kérés nélkül
(például `OASA_AUTOSTART` miatt) a folyamat felvevője nincs leállítva.
Ha a legutóbb indexelt szegmens óta eltelt idő meghaladja a szegmenshossz
kétszeresét plusz két percet (5 perces szegmensnél 12 perc), az állomás
`stale` állapotú, a `/api/health` `recording_status` mezője `degraded`, és
a naplóban egy sor jelzi az átmenetet. Az indítás utáni első ilyen
időtartam alatt az állapot `waiting`/`starting`. A megszakított futásokból
mentett (`salvaged`) szegmensek nem számítanak haladásnak. A figyelő nem indít újra,
nem állít le és nem módosít felvételt vagy fájlt.

Opcionális Telegram-riasztáshoz az `OASA_TELEGRAM_ALERT_CHATS` vesszővel
elválasztott chatazonosítóit kell megadni; mindegyiknek szerepelnie kell az
`OASA_TELEGRAM_CHATS` listában is, és a botnak írhatnia kell oda (privát
chatben a felhasználónak előbb el kell indítania a botot). Átmenetenként
(`stale`, illetve helyreállás) egy üzenet megy, az állomás azonosítójával,
nevével, az utolsó szegmens idejével és a felvevő állapotával, URL és
hibaüzenet nélkül. Sikertelen vagy bizonytalan kézbesítést csak naplóz,
nem ismétel; a riasztás nem tartós sor.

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
WAL-nak, átmeneti fájloknak és a mentésnek; a hálózatot és transzkódolási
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
Az állapot `warning`, ha a becslés 72 óránál kevesebb, és `low`, ha a szabad
hely már a minimum alatt van; a küszöbök körüli ingadozás nem vált
állapotot minden ellenőrzéskor. A figyelő a rögzítésfigyeléssel együtt
30 másodpercenként fut, és beállított riasztási chat esetén romlásonként
és helyreálláskor egy Telegram-üzenetet küld, URL és fájlútvonal nélkül.
A figyelő soha nem állítja le a rögzítést és nem töröl semmit.

**Megőrzés.** Az automatikus törlés alapból ki van kapcsolva, és két
külön lépéssel kapcsolható be:

1. Az állomás szerkesztésekor a „régebbi felvételek automatikus törlése”
   jelölőnégyzettel állomásonként. A megőrzési idő a meglévő „Megőrzés (nap)”
   mező; ez a régi adatbázisokban alapból 30, ezért önmagában soha nem töröl.
2. Az üzemeltető az `OASA_RETENTION_DELETE=true` beállítással engedélyezi a
   tényleges törlést. Enélkül a worker óránként csak naplózza, mit törölne, a
   webes felület „Megőrzés és tárhely” része és a hitelesített
   `/api/retention` pedig állomásonként előnézetet ad (szegmensszám, méret,
   legrégebbi és legújabb érintett idő, védett szegmensek).

Javasolt sorrend: bekapcsolás az állomásnál, az előnézet és a napló
ellenőrzése, friss mentés, és csak ezután az `OASA_RETENTION_DELETE=true`.

Az első futás a worker indulása után 2 perccel, utána óránként történik.
Csak azok a lezárt szegmensek törlődnek, amelyek vége régebbi a megőrzési
időnél. Megmaradnak:

- a szegmensek, amelyekhez bármilyen Archive.org szegmensfeltöltési feladat
  tartozik;
- a még nem kész (`pending`, `running`) részletexportok és a még nem kész
  átiratfeladatok időtartományába eső szegmensek;
- azok az indexsorok, amelyek fájlja hiányzik (például leválasztott kötet
  miatt), vagy a felvételi könyvtáron kívül van; ezeket az előnézet külön
  jelzi.

Minden törlés előbb bekerül a `go_retention_deletions` naplóba, a szegmens
indexsorával együtt egy tranzakcióban, és csak utána törlődik a fájl; ha a
folyamat közben leáll, a következő futás befejezi. Egy mentett
(`salvaged-*`) szegmenssel együtt törlődik a megszakított, nem indexelt
eredeti is. A futáskönyvtárak, a `segments.csv` és `run.json` fájlok és a
műsorlista (`metadata_logs`) megmaradnak; az újraindításkori helyreállítás a
törölt fájlokat kihagyja, nem jelzi hiányzóként. A már elkészült részletek
külön fájlok, ezért a forrásszegmensek törlése nem érinti őket.

Korlátok: a megőrzés csak az indexelt sorok alapján dönt; nem indexelt vagy
a régi alkalmazás által máshová írt fájlokat nem töröl. Kevés tárhely esetén
sincs vészhelyzeti törlés, és a tárhelybecslés nem számol a megőrzés által
később felszabadított hellyel. A törlés nem vonható vissza; a mentésből
való visszaállítás az egyetlen visszaút. Archive.org-ra feltöltött példány
a helyi törléstől függetlenül nyilvános marad.
