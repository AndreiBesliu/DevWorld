# Faza 1: lista planurilor (roadmap)

> **Stare:** aprobată de proprietar pe 2026-11-29 („Da, aprob lista”). Fiecare plan din listă se scrie în detaliu (ca planurile din Faza 0) și se aprobă înainte de cod (CLAUDE.md: „Work only from an implementation plan”).

**Sursa:** spec §16.6 (Faza 1, modificată de O21), §4 (hub), §5 (cloud), §6 (aplicațiile), §7 (contractul), §14 (teste), §15 (livrare). Decizii folosite: O18 (fără terminal), O21 (conturi în Faza 1, aplicație unică, „Hub” ales din aplicație), T42 (LAN fără domeniu), T44 (build-uri nesemnate pe hub-ul de test), T45–T47 (rezultatele Fazei 0).

## Cum e împărțită

Faza 1 are două părți (O21):

- **1a — hub-ul și aplicația acasă, gratuit.** Planurile F1-01…F1-09. Fără server, fără domeniu.
- **1b — conturile clienților.** Planurile F1-10…F1-12. Se scriu și se testează gratuit, în laborator (cloud-ul pornit local, în Docker). F1-12 pune cloud-ul pe internet și cere aprobarea bugetului (domeniile ≈ 20–40 €/an, serverul UE ≈ 6 €/lună; PH0-40).

Ordinea urmează dependențele: contractul și scheletul hub-ului întâi, apoi camerele, live-ul, înregistrarea, redarea, aplicația, shell-urile, livrarea. Fiecare plan se închide cu CI verde pe Linux și Windows (și Android, unde e cazul) și lasă produsul într-o stare care rulează.

## Planurile

| # | Plan | Ce aduce | Depinde de | Cerințe principale (lista completă în fiecare plan) |
|---|---|---|---|---|
| F1-01 | Contractul și scheletul `hubd` | `proto/` cu `ipcam.hub.v1` (buf, connect-go, TS generat), binarul `ipcam-hub` ca daemon: `config` (SQLite, revizii), `catalog` (schema §4.6), `audit` (înlănțuit), `health`, structura `<data>` (§4.9), jurnale JSONL, pornire/oprire curată | — | HUB-21, HUB-22, CTR-* |
| F1-02 | Camerele | Modulul `cameras` din detector: descoperire, adăugare manuală IP/RTSP, ONVIF (profiluri, PTZ, presetări, offset de ceas), parolele sigilate (`crypto`), substream cu acord, avertismente de securitate; simulatorul ONVIF în `e2e/simulators/` | F1-01 | HUB-03, HUB-10, HUB-12 |
| F1-03 | Live pe LAN | `live` (go2rtc `pkg/`), `session` (Pion, un PeerConnection, sloturi video, canalul `rpc`), `lanapi` (HTTPS 7443 autosemnat, `HIK`, mDNS), împerecherea locală (QR / `ticket.txt`, F1.X2) | F1-02 | HUB-01, HUB-02, HUB-05, HUB-06, HUB-26, HUB-27, APP-23 |
| F1-04 | Înregistrarea | `recorder` peste MediaMTX (patch-urile din c1), `rules` doar „disc local”: continuu / la mișcare (evenimentele ONVIF din c2) / oprit, pre-roll și post-roll, retenție, curățare de urgență, card SD (T40) | F1-02 | HUB-04, HUB-07…09, HUB-11, HUB-13, HUB-17, HUB-25, SUC-05 |
| F1-05 | Redarea | `playback`: timeline din catalog, miniaturi, HLS, export MP4 (`moov` la început), clipuri pe keyframe | F1-04 | HUB-20 |
| F1-06 | Aplicația (SPA) | `@ipcam/core` (sesiunea, §6.3), ecranele MVP din §6.4 pentru Faza 1: asistentul de adăugare (F2), grila live și ecranul complet, PTZ, setările de înregistrare, timeline și export, alertele în aplicație, RO/EN, funcțiile GDPR locale; limita bazei de date a hub-ului setată de fiecare client în setările de stocare (implicit 4 GB, HUB-20): hub-ul o respectă ca pe o retenție, ștergând întâi cele mai vechi înregistrări, cu avertisment înainte (cerința proprietarului din 2026-12-07) | F1-03, F1-05 | APP-02…05, APP-10, APP-11, APP-21, APP-22 |
| F1-07 | Shell-urile și „Hub” din aplicație | Tauri pe Windows: o singură aplicație; „Folosește acest PC ca Hub” instalează serviciul `ipcam-hub` (UAC o dată) și îl împerechează, fără terminal (O18, O21); starea și jurnalul hub-ului în aplicație (APP-24); mutarea din aplicație a folderului de instalare (și a celui de date) în alt folder sau pe altă partiție: aplicația oprește serviciul, mută fișierele, reînregistrează serviciul (UAC o dată) și pornește din nou, cu revenire la locul vechi dacă ceva eșuează (cerința proprietarului din 2026-12-05; F1-08 păstrează sloturile A/B la noua cale). Android: shell-ul subțire cu `lan-http`, scanarea QR, găsirea hub-urilor în rețea (O19) | F1-06 | APP-17, APP-19 (originile shell-urilor), APP-24, HUB-18 |
| F1-08 | Livrarea și laboratorul | Imaginile Docker (amd64, arm64, arm/v7, T39) pentru Pi și Linux, `updater` A/B cu rollback (chei de test, TUF), laboratorul E2E (simulatoare, replay din fixture-urile G1, PH1-03, PH1-04), licențe și SBOM | F1-07 | HUB-14…16, HUB-19, HUB-34, PH1-03…05 |
| F1-09 | Rularea de 7 zile a proprietarului | Ghidul în română; hub-ul pe PC-ul sau pe Pi-ul proprietarului, cu camerele lui, 7 zile (PH1-02); aici se verifică și evenimentele ONVIF pe camerele reale (G17, T47) | F1-08 | PH1-02, PH1-06 |
| F1-10 | Cloud-ul: conturi și dispozitive (laborator) | `cloud/`: binarul `ipcam-cloud` (§5.1), PostgreSQL + goose + sqlc, `auth` și `accounts` (email + parolă cu cheie derivată pe client, TOTP, sesiuni), `devices`, `audit`; furnizorul OIDC fals; ecranele de cont în aplicație | F1-06 | CLD-01…05, CLD-10, CLD-20 |
| F1-11 | Hub-ul legat de cont (laborator) | `pairing` (QR și cod, T19), `gateway` și `cloudlink` pe `link/v1`, `entitlements` (planul `free`), izolarea între conturi (fiecare vede doar hub-urile, camerele și dispozitivele lui), exportul datelor și ștergerea contului | F1-10, F1-07 | CLD-06, CLD-07, CLD-14, CLD-17, CLD-18, FLW-01…04 |
| F1-12 | Cloud-ul pe internet | **Cere aprobarea bugetului.** Domeniile (OWN-04), serverul UE (OWN-11), DNS-ul Cloudflare (OWN-12); `certs` (certificatul LAN per hub, ACME DNS-01), găzduirea SPA-ului, backup și monitorizare (§13.9, §15.5); PH1-07 | F1-11 + aprobarea | CLD-15, CLD-19, CLD-22, PH1-07, APP-19 (originile web) |

## Ce nu intră în Faza 1

Accesul de oriunde (signaling, TURN: Faza 2), stocarea în cloud și criptarea pe destinații (Faza 3), magazinele, semnarea și installer-ul public (Faza 4). Canalul beta așteaptă infrastructura de semnare din Faza 0-bis (T44), deci până atunci hub-ul de test primește build-uri CI nesemnate.

## Riscuri cunoscute

- G14, G15 și G17 nu au verdict (T47). G17 se verifică în F1-09; G14 și G15 înainte de Faza 3.
- Aplicația pe Windows instalează un serviciu, deci cere drepturi de administrator o dată (UAC). Fără semnătura de cod, Windows SmartScreen poate avertiza la instalare (RSK-20); asta se rezolvă în Faza 4, cu OWN-19.
- 1b schimbă ordinea din spec: conturile vin înaintea accesului de oriunde. Contractul `link/v1` se proiectează complet în F1-11, ca Faza 2 să adauge doar signaling și TURN.
