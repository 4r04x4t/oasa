# OASA – Online Audio Stream Archiver

English: [README.md](README.md)

Kísérleti Go-alkalmazás internetes hangfolyamok rögzítésére, visszahallgatására
és kiválasztott részletek megosztására. A folyamatosságot, az időpontokat és
a hozzáféréseket körültekintően kell kezelni: a helyi tesztek nem igazolják
a 24/7 működést vagy az adásidő pontos egyezését.

Az alkalmazás egy mindig futó Linux VPS-en vagy számítógépen FFmpeg és
ffprobe segítségével rögzít. A webes kezelőfelület és az opcionális Telegram
webhook külön, állapot nélküli előtéren is futhat; a felvétel, SQLite,
fájlok és háttérfeladatok továbbra is a tartós workeren maradnak. A rövid
életű serverless függvények önmagukban nem biztosítanak folyamatos rögzítést.
Más operációs rendszeren vagy architektúrán a működés nincs igazolva.

## Fő funkciók

- Felület, bot és riasztások 12 nyelven: angol (ez az alapértelmezés), magyar,
  cseh, francia, lengyel, német, olasz, orosz, román, spanyol, szlovák és ukrán,
  az `OASA_LANGUAGE` beállítással vagy böngészőnként a fejlécben. Részletek:
  [nyelv](docs/experimental-go.hu.md#nyelv).
- Hitelesített állomáskezelés, indítás/leállítás; automatikus formátumválasztás
  forrásvizsgálattal (változatlan másolat, ha lehet), helytakarékos mód,
  `efficient` profil (MP3-ból Opus kb. fele bitrátán), `lossless` profil
  (másolat vagy FLAC), a géphez igazított kódolási erőfeszítésű Opus profilok
  és MP3/AAC/Opus átkódolás. Részletek és veszteségmentesség:
  [formátumválasztás](docs/experimental-go.hu.md#formátumválasztás).
- Állomásonként több stream párhuzamos rögzítése (pl. MP3 és AAC, vagy
  tartalék szerver), mindegyik külön sávként; kapacitásáttekintés (CPU,
  sávszélesség rögzítőnként) és korlátok, amelyek betelésekor új rögzítő nem
  indul. Részletek:
  [kiegészítő streamek](docs/experimental-go.hu.md#kiegészítő-streamek-állomásonként),
  [kapacitás](docs/experimental-go.hu.md#kapacitás-és-korlátok).
- Löketszerű források (élő HLS, Ogg FLAC) folyamatos újracsatlakozás nélkül
  rögzíthetők: a médiaóra tűréshatára a forrás szállítási módját követi; a
  FLAC forrásokat folytonos időbélyegekkel, veszteségmentesen kódolja újra.
  Részletek:
  [médiaóra és löketszerű források](docs/experimental-go.hu.md#médiaóra-és-löketszerű-források).
- Beállítás minden szálkészlethez és sebességkorláthoz: párhuzamos exportok,
  napi archívumok, indexelés, keresővizsgálatok, műsorújság-letöltések,
  feltöltések és átiratok; FFmpeg-szálak; belépési, API-, letöltési,
  megosztási és bot-parancskorlátok (HTTP 429 Retry-After fejléccel);
  közös, kiszolgálónkénti kéréskorlát a kaparáshoz, feltöltési sávszélesség és
  a Telegram-küldések ütemezése. Részletek:
  [szálak és sebességkorlátok](docs/experimental-go.hu.md#szálak-és-sebességkorlátok).
- Adatforgalmi és tárhelykorlátok ingyenes keretekhez és forgalomarányos
  csomagokhoz: helyi tárhelykorlát (állomásonként is), amely leállít, törli a
  legrégebbi ellenőrzött felvételeket vagy távoli tárolásba helyezi őket;
  célhelyenkénti korlátok a tárolt bájtokra, az S3 A és B osztályú
  műveleteire és a feltöltésekre (`r2-free` előbeállítással); havi bejövő és
  kimenő adatkorlát beállítható nullázási nappal. A korlát fölötti munka
  visszatartásra kerül, sosem vész el; mérők a webes felületen és a Telegram
  `/usage` parancsában. Részletek:
  [adatforgalmi és tárhelykorlátok](docs/experimental-go.hu.md#adatforgalmi-és-tárhelykorlátok).
- Opcionális egyedi User-Agent állomásonként vagy kiegészítő streamenként az
  ismeretlen klienseket elutasító szerverekhez; üresen az alapértelmezés marad.
  Részletek: [egyedi User-Agent](docs/experimental-go.hu.md#egyedi-user-agent).
- Állomásonkénti időzóna és hely: az idővonal, a műsorlisták, az időmezők, a
  napi jegyzetek, az Archive.org-leírások és a Telegram-válaszok állomásidőt
  mutatnak az UTC-eltolással, a napi archívum napjai pedig UTC szerintiek
  maradnak; a hely a jegyzetekbe és az Archive.org metaadatai közé kerül.
  Részletek: [az állomás időzónája és helye](docs/experimental-go.hu.md#az-állomás-időzónája-és-helye).
- Opcionális, állomásonkénti műsorszám-statisztika (alapból kikapcsolva): a
  legtöbbet játszott műsorszámok és előadók, ismétlési időközök, lejátszások
  óránként, CSV/JSON-export és Telegram `/top` és `/plays`. Részletek:
  [műsorszám-statisztika](docs/experimental-go.hu.md#műsorszám-statisztika).
- Megszakításálló rögzítés: önálló szegmensek, azonnali kiírás, `fsync`, és a
  leállított vagy megszakadt felvétel végének mentése az eredeti módosítása
  nélkül.
- Lezárt szegmensekből álló idővonal, tartománykérések, hézagokat tiszteletben
  tartó visszajátszás és legfeljebb 12 órás MP3/Opus/FLAC részletek; vizuális
  napsáv nagyítással, kimaradásokkal, mentett részekkel, címekkel és a
  lejátszási pozícióval; kattintásra lejátszás, húzással részlet- vagy
  átirattartomány kijelölése (billentyűzettel is). Részletek:
  [vizuális idővonal](docs/experimental-go.hu.md#vizuális-idővonal).
- Részletek MP3, Opus, FLAC vagy az eredeti kodek formájában, részletenként
  választható bitrátával, csatornaszámmal és mintavétellel; az eredeti
  szegmensek letölthetők az idővonalról. Részletek:
  [részletformátumok és eredeti szegmensek](docs/experimental-go.hu.md#részletformátumok-és-eredeti-szegmensek).
- Műsorújság (EPG) az állomások weboldalaiból (schema.org-adatok vagy
  egyszerű kinyerési szabályok), iCalendar-csatornákból, XMLTV-műsorújságokból
  és a stream megfigyelt címeiből vagy HLS ID3-címkéiből: a nap adásai
  megtekinthetők, egy adás az elejétől lejátszható vagy az adás címével
  részletként kivágható, a Telegramon pedig a `/programmes` listázza őket.
  Részletek: [műsorújság](docs/experimental-go.hu.md#műsorújság-epg).
- Címváltozások és történeti műsorlista ICY metaadatból, MP3/ADTS adásba
  ágyazott ID3 címkékből, Ogg Vorbis/Opus/FLAC megjegyzésekből és HLS ID3 vagy
  `EXT-X-DATERANGE` címekből, kezdettel és véggel, állomásonkénti
  előadó/cím sorrenddel és szlogeneket kiszűrő kizárólistával. A címek
  időzítése hozzávetőleges (megfigyelési idő). Sok adó nem ad címet.
- Csak címeket gyűjtő állomások: a változó címek napi TXT-fájlba mentése
  (csak műsorlista vagy időbélyegekkel) a hang mentése nélkül; bármely nap
  címei TXT-ként is letölthetők mindkét formátumban, a webes felületen és a
  Telegram `/metalog` paranccsal. Részletek:
  [címek](docs/experimental-go.hu.md#címek-és-csak-címeket-gyűjtő-állomások).
- Kísérleti, kérésre készülő átirat (legfeljebb 4 órás tartomány) helyi
  whisper.cpp-vel, a Cloudflare Workers AI ingyenes keretével (napi
  Neuron-kerettel), vagy kifejezett beállítással külső OpenAI-kompatibilis
  szolgáltatóval; állomásonként bekapcsolható automatikus átírás (beszéd,
  kiválasztott adások vagy minden); TXT/SRT/VTT/JSON letöltés feladatonként és
  naponként, lejátszással szinkron átiratpanel, és egyetlen keresés az
  átiratokban, számcímekben és adáscímekben (Telegram `/search` is). Részletek:
  [átirat](docs/experimental-go.hu.md#átirat-beszédfelismerés).
- Összefoglalók és fordítások (kísérleti): átiratok, adások és teljes napok
  gépi összefoglalója, átiratok (lefordított SRT/VTT-vel), összefoglalók és
  adásszövegek fordítása, valamint Telegram `/summary`, `/translate` és
  `/ask`; a Cloudflare Workers AI ingyenes keretével (az átírással közös
  Neuron-kerettel), helyi OpenAI-kompatibilis kiszolgálóval (pl. Ollama),
  vagy csak kifejezett felsorolás esetén a fizetős Claude API-val. Részletek:
  [összefoglalók és fordítások](docs/experimental-go.hu.md#összefoglalók-és-fordítások-nyelvi-modellek).
- Napi archívum: az állomás minden lezárult UTC-napja egy FLAC (vagy
  változatlan) fájlban és egy minden hézagot és címet felsoroló jegyzetfájlban,
  helyben megőrizve, és kérésre naponként nyilvános Archive.org elembe
  feltöltve, részletes leírással; kérésre óránkénti feltöltéssel, utólagos
  kiegészítésekkel (átiratok, előkerült hang) és a feltöltött napok leírásának
  automatikus frissítésével, az Archive.org-hoz igazított ütemezéssel és a már
  ott lévő tartalom feltöltése nélkül. Minden nap mellé JSON számlista,
  CUE-lap, műsorfájlok (JSON, XMLTV) és FLAC/MP3 címkék, minden állomáshoz
  archívumindex (JSON, CSV, HTML) is készül. Részletek:
  [napi archívum](docs/experimental-go.hu.md#napi-archívum) és
  [archívumindexek](docs/experimental-go.hu.md#archívumindexek).
- Feltöltési áttekintés: hová (Archive.org, S3, FTP vagy csak helyben) és
  milyen gyakran tölt fel az egyes állomás, az Archive.org sor és ütemezés,
  az elküldött adatmennyiség, a legutóbbi elemek és a hibák Újra és Kihagyás
  gombbal, a részletek automatikus feltöltése, „Stream URL másolása” gomb,
  valamint Telegram `/uploads`, `/stream` és `/ia…` parancsok. Részletek:
  [feltöltési áttekintés](docs/experimental-go.hu.md#feltöltési-áttekintés).
- Privát másolatok S3-kompatibilis tárolóba (AWS S3, Cloudflare R2,
  DigitalOcean Spaces, Backblaze B2, MinIO, Google Cloud Storage) vagy
  FTP/FTPS kiszolgálóra, bármilyen helyi törlés előtt igazolva. Részletek:
  [privát másolatok](docs/experimental-go.hu.md#privát-másolatok-s3-és-ftp).
- Titkosított, ütemezett adatbázis-mentés S3-ra vagy FTP-re, induláskori
  automatikus visszaállítással, a szegmensek folyamatos távoli tárolása
  választható helyi törléssel, valamint a beállítások exportja és importja
  (a figyelt szerverekkel és az állomásonkénti statisztikai, átirat- és
  összefoglaló-szabályokkal együtt).
  Részletek: [biztonsági mentés és távoli tárolás](docs/experimental-go.hu.md#biztonsági-mentés-és-távoli-tárolás).
- Archívumkezelés: részletek, napi archívumok, időszakok és állomások
  átnevezése, törlése (jelszóval megerősítve, összeomlásbiztosan) és
  áthelyezése; az adatkönyvtár offline áthelyezése; műveleti napló.
  Részletek: [az archívum kezelése](docs/experimental-go.hu.md#az-archívum-kezelése-átnevezés-törlés-áthelyezés).
- Lejáró, visszavonható helyi megosztások és külön jóváhagyott, **nyilvános**
  Archive.org feltöltés, az átvételtől elkülönített feldolgozási állapottal.
- Opcionális, korlátozott Telegram felhasználókhoz és chatekhez kötött bot
  és tartós webhook-sor; a bot jelenleg nem támogat minden webes műveletet.
- Telegram-bot: a kész részletek és a napi archívum napjai listázhatók és
  letölthetők (50 MB-ig fájlként a csevegésben, a nagyobbak Archive.org- vagy
  24 órás linkként).
- Stream-cím kereső az állomásűrlapon: az állomás weboldalából vagy név
  alapján a radio-browser.info, rcast.net és onlinestream.live címtárakból
  keres, a jelölteket rövid beolvasással ellenőrzi (kodek, bitráta, élő-e,
  küld-e számcímeket); a találatokat csatornánként, a bitráta-változatokat és
  egy állomás címtárbeli csatornáit egymás mellett mutatja. Privát hálózatot nem
  ér el, semmit nem ment; részletek:
  [stream-cím keresése](docs/experimental-go.hu.md#stream-cím-keresése).
- Figyelt Icecast- és SHOUTcast-szerverek: csatolási pontjaik, hallgatóik és
  aktuális címeik a nyilvános állapotoldalakról, előzményekkel, exporttal, a
  csatolási pontok állomásokhoz kapcsolásával és a hangot sosem megnyitó,
  csak címeket gyűjtő állomásokkal; részletek:
  [figyelt szerverek](docs/experimental-go.hu.md#figyelt-icecast--és-shoutcast-szerverek).
- Kísérleti rögzítésfigyelés: a hitelesített állapotjelzés és opcionális
  Telegram-riasztás jelzi, ha egy rögzítendő állomás nem készít új lezárt
  szegmenst. A worker saját kiesését nem tudja jelezni.
- Kísérleti tárhelyfigyelés becsült megtelési idővel és riasztással, valamint
  alapból kikapcsolt, állomásonként és üzemeltetői szinten is külön
  engedélyezendő megőrzési törlés előnézettel:
  [megőrzés és tárhely](docs/experimental-go.hu.md#megőrzés-és-tárhelyfigyelés).

Ingyenes üzemeltetési lehetőségek (ellenőrizve: 2026-12-10): [deploy/FREE-HOSTING.md](deploy/FREE-HOSTING.md).

## Telepítés (Linux, systemd)

```sh
./install.sh --dry-run    # minden lépés kiírása változtatás nélkül
sudo ./install.sh         # fordítás, telepítés és a szolgáltatás indítása
```

A telepítő ellenőrzi az FFmpeg-et (Opus és MP3 kódolóval), a Go-t és a C
fordítót (`--install-deps` az apt, dnf vagy pacman segítségével telepíti a
hiányzó csomagokat), lefordítja az `oasa` programot, létrehozza az `oasa`
rendszerfelhasználót, a `/var/lib/oasa` könyvtárat és az `/etc/oasa/oasa.env`
fájlt, telepít egy `127.0.0.1:8000` címen figyelő, megerősített systemd
szolgáltatást, elindítja, és egyszer megmutatja a generált első
adminisztrátort. Újrafuttatva frissíti a programot, az adatokat és a
beállításokat megtartja; a `sudo ./install.sh --uninstall` eltávolítja a
szolgáltatást és a programot, a felvételeket, az adatbázist és a
beállításokat soha. Részletek:
[telepítés](docs/experimental-go.hu.md#telepítés).

## Fordítás

Go 1.24, C fordító és CGO, valamint futtatáskor FFmpeg és ffprobe szükséges.
Az FFmpeg `libopus` és `libmp3lame` kódolók a megfelelő formátumokhoz
szükségesek. Python nem futásidejű függőség.

```sh
CGO_ENABLED=1 go build -o oasa ./cmd/oasa
go build -o oasa-frontend ./cmd/oasa-frontend
```

Új telepítésnél külön, tartós, védett `OASA_STORAGE` könyvtárat, egy
16 karakteres `OASA_ADMIN_ID` azonosítót és legalább 12 bájtos, egyedi
`OASA_ADMIN_PASSWORD` jelszót kell beállítani. Nincs alapértelmezett
jelszó. A kiszolgáló alapból csak `127.0.0.1:8000` címen figyel.

A részletes beállítások, Telegram, Archive.org, TLS, biztonsági mentés,
régi adatbázis migrációja és korlátok: [üzemeltetési útmutató](docs/experimental-go.hu.md).
Példák: [systemd](deploy/oasa.service), [Docker](Dockerfile) és
[Compose](deploy/compose.yaml). A nyilvános eléréshez megfelelő HTTPS
reverse proxy és hozzáférés-korlátozás szükséges.

Az elődprojektek ötletei közül a rádiófelvétel és formátumválasztás
[radioarchiver](https://github.com/4r04x4t/radioarchiver) alapján is újra
lett tervezve; a megvalósítás önálló Go-kód.
A webes felület a [Modern Web Guidance](https://github.com/GoogleChrome/modern-web-guidance)
hozzáférhetőségi, űrlap- és médiavezérlési útmutatásait is figyelembe veszi.
