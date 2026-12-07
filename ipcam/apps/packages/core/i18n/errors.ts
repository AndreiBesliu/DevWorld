// User-facing texts for the hub's typed errors (spec §7.4). The UI shows these
// instead of server messages, so every ErrorReason must have a text in every
// language; the test enforces it.
import { Code } from '@connectrpc/connect';
import { ErrorReason } from '@ipcam/api';

export type Lang = 'ro' | 'en';

type KnownReason = Exclude<ErrorReason, ErrorReason.UNSPECIFIED>;

const reasonTexts: Record<Lang, Record<KnownReason, string>> = {
  ro: {
    [ErrorReason.PROTOCOL_TOO_OLD]: 'Aplicația sau hub-ul are nevoie de o actualizare.',
    [ErrorReason.DEVICE_NOT_TRUSTED]: 'Acest dispozitiv nu este încă împerecheat cu hub-ul.',
    [ErrorReason.PERMISSION_NOT_GRANTED]: 'Nu ai permisiunea pentru această acțiune.',
    [ErrorReason.CAMERA_UNREACHABLE]: 'Camera nu răspunde. Verifică dacă este pornită și în rețea.',
    [ErrorReason.CAMERA_AUTH_FAILED]: 'Camera a refuzat utilizatorul sau parola.',
    [ErrorReason.CAMERA_TIME_SKEW]: 'Ceasul camerei este decalat. Verifică ora din setările camerei.',
    [ErrorReason.CAMERA_ONVIF_DISABLED]: 'ONVIF este oprit pe cameră. Pornește-l din setările camerei.',
    [ErrorReason.CAMERA_SESSION_LIMIT]: 'Camera are prea multe conexiuni deschise.',
    [ErrorReason.PTZ_NOT_SUPPORTED]: 'Camera nu se poate roti sau mări.',
    [ErrorReason.DISK_NEARLY_FULL]: 'Discul hub-ului este aproape plin.',
    [ErrorReason.PLAYBACK_NOT_FOUND]: 'Redarea s-a încheiat. Pornește-o din nou.',
    [ErrorReason.NOTHING_RECORDED]: 'Nu există înregistrări în intervalul ales.',
    [ErrorReason.EXPORT_TOO_LARGE]: 'Intervalul e prea lung pentru un export (cel mult 4 GiB). Alege un interval mai scurt.',
    [ErrorReason.DISK_FULL]: 'Hub-ul nu are destul spațiu liber pentru export.',
    [ErrorReason.STORAGE_AUTH_EXPIRED]: 'Conectarea la spațiul de stocare a expirat. Conectează-te din nou.',
    [ErrorReason.STORAGE_QUOTA_FULL]: 'Spațiul de stocare este plin.',
    [ErrorReason.STORAGE_RATE_LIMITED]: 'Spațiul de stocare limitează temporar încărcările.',
    [ErrorReason.ENCRYPTION_KEY_MISSING]: 'Lipsește cheia de criptare pentru aceste înregistrări.',
    [ErrorReason.HUB_OFFLINE]: 'Hub-ul nu este conectat.',
    [ErrorReason.PAIRING_EXPIRED]: 'Codul de împerechere a expirat. Generează unul nou.',
    [ErrorReason.PAIRING_RATE_LIMITED]: 'Prea multe încercări de împerechere. Încearcă din nou peste câteva minute.',
    [ErrorReason.CONFIG_CONFLICT]: 'Setările au fost schimbate între timp de pe alt dispozitiv. Reîncarcă și încearcă din nou.',
    [ErrorReason.ENTITLEMENT_LIMIT]: 'Ai atins limita planului tău.',
  },
  en: {
    [ErrorReason.PROTOCOL_TOO_OLD]: 'The app or the hub needs an update.',
    [ErrorReason.DEVICE_NOT_TRUSTED]: 'This device is not paired with the hub yet.',
    [ErrorReason.PERMISSION_NOT_GRANTED]: 'You do not have permission for this action.',
    [ErrorReason.CAMERA_UNREACHABLE]: 'The camera is not responding. Check that it is on and connected.',
    [ErrorReason.CAMERA_AUTH_FAILED]: 'The camera rejected the username or password.',
    [ErrorReason.CAMERA_TIME_SKEW]: "The camera's clock is off. Check the time in the camera's settings.",
    [ErrorReason.CAMERA_ONVIF_DISABLED]: "ONVIF is turned off on the camera. Turn it on in the camera's settings.",
    [ErrorReason.CAMERA_SESSION_LIMIT]: 'The camera has too many open connections.',
    [ErrorReason.PTZ_NOT_SUPPORTED]: 'The camera cannot pan, tilt or zoom.',
    [ErrorReason.DISK_NEARLY_FULL]: "The hub's disk is nearly full.",
    [ErrorReason.PLAYBACK_NOT_FOUND]: 'The playback has ended. Start it again.',
    [ErrorReason.NOTHING_RECORDED]: 'There are no recordings in the chosen range.',
    [ErrorReason.EXPORT_TOO_LARGE]: 'The range is too long for one export (4 GiB at most). Choose a shorter range.',
    [ErrorReason.DISK_FULL]: "The hub doesn't have enough free space for the export.",
    [ErrorReason.STORAGE_AUTH_EXPIRED]: 'The storage sign-in has expired. Sign in again.',
    [ErrorReason.STORAGE_QUOTA_FULL]: 'The storage is full.',
    [ErrorReason.STORAGE_RATE_LIMITED]: 'The storage is temporarily limiting uploads.',
    [ErrorReason.ENCRYPTION_KEY_MISSING]: 'The encryption key for these recordings is missing.',
    [ErrorReason.HUB_OFFLINE]: 'The hub is not connected.',
    [ErrorReason.PAIRING_EXPIRED]: 'The pairing code has expired. Create a new one.',
    [ErrorReason.PAIRING_RATE_LIMITED]: 'Too many pairing attempts. Try again in a few minutes.',
    [ErrorReason.CONFIG_CONFLICT]: 'The settings were changed from another device. Reload and try again.',
    [ErrorReason.ENTITLEMENT_LIMIT]: "You have reached your plan's limit.",
  },
};

const codeTexts: Record<Lang, Partial<Record<Code, string>> & { fallback: string }> = {
  ro: {
    [Code.Unavailable]: 'Hub-ul nu poate fi contactat acum. Încearcă din nou.',
    [Code.DeadlineExceeded]: 'Hub-ul răspunde prea încet. Încearcă din nou.',
    [Code.Unauthenticated]: 'Trebuie să te conectezi din nou.',
    [Code.PermissionDenied]: 'Nu ai permisiunea pentru această acțiune.',
    [Code.InvalidArgument]: 'Unele valori nu sunt valide.',
    [Code.NotFound]: 'Elementul nu mai există.',
    [Code.ResourceExhausted]: 'Prea multe cereri. Încearcă din nou peste puțin timp.',
    fallback: 'A apărut o eroare neașteptată.',
  },
  en: {
    [Code.Unavailable]: 'The hub cannot be reached right now. Try again.',
    [Code.DeadlineExceeded]: 'The hub is responding too slowly. Try again.',
    [Code.Unauthenticated]: 'You need to sign in again.',
    [Code.PermissionDenied]: 'You do not have permission for this action.',
    [Code.InvalidArgument]: 'Some values are not valid.',
    [Code.NotFound]: 'The item no longer exists.',
    [Code.ResourceExhausted]: 'Too many requests. Try again shortly.',
    fallback: 'An unexpected error occurred.',
  },
};

/**
 * Returns the text to show for an error. A known reason wins; an unspecified
 * or unknown reason (a newer hub) falls back to a generic text for the code.
 */
export function errorText(reason: ErrorReason, code: Code, lang: Lang): string {
  const byReason = (reasonTexts[lang] as Partial<Record<number, string>>)[reason];
  if (byReason !== undefined) {
    return byReason;
  }
  const texts = codeTexts[lang];
  return texts[code] ?? texts.fallback;
}
