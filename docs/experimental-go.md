# OASA – kísérleti Go-változat

**Nem éles üzemre kész.** A rögzítő, a helyreállítás és a telepítési
határfelületek kísérletiek; rövid helyi tesztek nem igazolják a folyamatos
üzemet. A régi Python-kiszolgáló nem biztonságos nyilvános használatra.
Ne futtassa a két változatot ugyanazon az adattáron egyszerre.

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

Másolásnál MP3, AAC, Opus, Vorbis és FLAC bemenet támogatott; a kimenethez
a forrás kodekjét ffprobe állapítja meg. Opus zenei 64/96/128 kbit/s és
beszéd mono 24/32 kbit/s profilok, valamint a régi MP3/AAC/Opus átkódolás
választható. A transzkódolás CPU-t igényel; a másolás nem garantál
bitazonos konténert. Automatikus megőrzési törlés még nincs.
A szintetikus tesztek ellenőrzik a kimeneti kodeket, a beszédprofilok
monó csatornáját és hogy a 128k zenei profil az adott zajmintán nagyobb
fájlt készít a 64k profilnál. Ez nem hallásos minőségértékelés; a VBR
fájlméret és a hallható minőség a műsortól függ.

Az ICY StreamTitle-t külön kapcsolat figyeli; a két kapcsolat pufferelése
eltérhet, ezért az időzítés hozzávetőleges. A történeti cím csak igazolt
metaadat-lefedettségen belül jelenik meg. HLS timed ID3 és külső felismerés
nincs megvalósítva; sok adó egyáltalán nem szolgáltat címet. A nyers cím
és a felismerhető előadó/cím a naplóban marad. A részlet megosztási linkje
lejáró bearer titok: bárki letöltheti, aki megszerzi. Ne ossza meg
bizalmas tartalomhoz jogosulatlanokkal.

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
`/start`, `/stations`, `/now ID`, `/history ID`, `/archives ID`, `/jobs`,
`/start_recording ID`, `/stop_recording ID`, `/clip ID KEZDET VÉG`
(RFC3339 időpontokkal), valamint `/share FELADAT` a kész részlethez.
Az utóbbi négy parancs adminjogot igényel. A műsorlista és archívum
parancs opcionális oldalszámot és navigációs gombokat is támogat. Közvetlen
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

### Rögzítés haladásának figyelése

A worker 30 másodpercenként ellenőrzi azokat az állomásokat, amelyeknek
rögzíteniük kell: ahol a tartós indítási kérés aktív, vagy kérés nélkül
(például `OASA_AUTOSTART` miatt) a folyamat felvevője nincs leállítva.
Ha a legutóbb indexelt szegmens óta eltelt idő meghaladja a szegmenshossz
kétszeresét plusz két percet (5 perces szegmensnél 12 perc), az állomás
`stale` állapotú, a `/api/health` `recording_status` mezője `degraded`, és
a naplóban egy sor jelzi az átmenetet. Az indítás utáni első ilyen
időtartam alatt az állapot `waiting`/`starting`. A figyelő nem indít újra,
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
