/*
 * Academic client: a drop-in libcurl.dll for the game, built on WinHTTP.
 *
 * The game imports eleven libcurl functions and uses a small, fixed subset of them: easy handles
 * with NOSIGNAL, TIMEOUT, URL, HTTPHEADER, CAINFO, ERRORBUFFER, WRITEFUNCTION, WRITEDATA and
 * HTTPPOST; forms built only from COPYNAME + COPYCONTENTS + CONTENTSLENGTH; and getinfo for
 * RESPONSE_CODE. This file implements exactly that on top of Windows' own HTTP stack, so requests
 * use modern TLS and the Windows certificate store instead of the game's 2012-era OpenSSL.
 *
 * Requests for the game's original servers are redirected to DEFAULT_SERVER, or to the server
 * named in academic.ini (optional, next to the game's exe). The News page is loaded by the game's
 * embedded browser rather than through libcurl, so its base URL is also patched in the game's
 * memory at load time.
 *
 * academic.ini (every key optional):
 *     server = https://example.net/   ; base URL for game and news requests (default: DEFAULT_SERVER);
 *                                     ; must be https:// unless it is this machine (localhost)
 *     news   = http://example.net/    ; base URL for the embedded News page (default: server
 *                                     ; with http://, since that browser predates modern TLS)
 *     log    = 1                      ; append request summaries to academic.log
 *     insecure = 1                    ; skip certificate checks (local testing only)
 *
 * Build (32-bit, like the game):
 *     zig cc -target x86-windows-gnu -shared -O2 -s -o libcurl.dll academic.c -lwinhttp
 * Add -DDEFAULT_SERVER='"https://example.net/"' to build for a different server.
 */

#define WIN32_LEAN_AND_MEAN
#define _CRT_SECURE_NO_WARNINGS
#include <windows.h>
#include <winhttp.h>
#include <stdarg.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#define EXPORT __declspec(dllexport)

/* ------------------------------------------------------------------ libcurl ABI subset */

typedef int CURLcode;
typedef int CURLFORMcode;
typedef size_t (*write_fn)(char *ptr, size_t size, size_t nmemb, void *userdata);

enum {
    CURLE_OK = 0,
    CURLE_UNSUPPORTED_PROTOCOL = 1,
    CURLE_FAILED_INIT = 2,
    CURLE_URL_MALFORMAT = 3,
    CURLE_COULDNT_RESOLVE_HOST = 6,
    CURLE_COULDNT_CONNECT = 7,
    CURLE_WRITE_ERROR = 23,
    CURLE_OUT_OF_MEMORY = 27,
    CURLE_OPERATION_TIMEDOUT = 28,
    CURLE_SSL_CONNECT_ERROR = 35,
    CURLE_BAD_FUNCTION_ARGUMENT = 43,
    CURLE_UNKNOWN_OPTION = 48,
    CURLE_SEND_ERROR = 55,
    CURLE_RECV_ERROR = 56,
};

enum {
    CURLOPT_TIMEOUT = 13,
    CURLOPT_NOSIGNAL = 99,
    CURLOPT_WRITEDATA = 10001,
    CURLOPT_URL = 10002,
    CURLOPT_ERRORBUFFER = 10010,
    CURLOPT_HTTPHEADER = 10023,
    CURLOPT_HTTPPOST = 10024,
    CURLOPT_CAINFO = 10065,
    CURLOPT_WRITEFUNCTION = 20011,
};

enum { CURLINFO_RESPONSE_CODE = 0x200002 };

enum {
    CURLFORM_COPYNAME = 1,
    CURLFORM_COPYCONTENTS = 4,
    CURLFORM_CONTENTSLENGTH = 6,
    CURLFORM_END = 17,
};
enum { CURL_FORMADD_OK = 0, CURL_FORMADD_MEMORY = 1, CURL_FORMADD_UNKNOWN_OPTION = 3, CURL_FORMADD_INCOMPLETE = 4 };

#define CURL_ERROR_SIZE 256

/* Same layout as libcurl's, in case the caller walks the list. */
struct curl_slist {
    char *data;
    struct curl_slist *next;
};

/* Opaque to the caller, which only passes the head back to us. */
struct curl_httppost {
    struct curl_httppost *next;
    char *name;
    char *contents;
    size_t length;
};

typedef struct {
    char *url;
    long timeout_s;
    struct curl_slist *headers;
    struct curl_httppost *form;
    write_fn writefn;
    void *writedata;
    char *errorbuf;
    long response_code;
} CURL;

/* ------------------------------------------------------------------ configuration and logging */

#define ORIG_SERVER "https://prod-ha-server.robotentertainment.com/"
#define ORIG_NEWS "https://prod-ha-news.robotentertainment.com/"

#ifndef DEFAULT_SERVER
#define DEFAULT_SERVER "https://academic.chounard.cloud/"
#endif

static struct {
    char server[512];
    char news[512];
    int log;
    int insecure;
} cfg;

static char base_dir[MAX_PATH];
static char patched_news[64]; /* the padded news base written into the game, if any */
static HINTERNET session;
static CRITICAL_SECTION log_lock;

static void alog(const char *fmt, ...) {
    if (!cfg.log)
        return;
    char path[MAX_PATH + 32];
    snprintf(path, sizeof path, "%sacademic.log", base_dir);
    EnterCriticalSection(&log_lock);
    FILE *f = fopen(path, "a");
    if (f) {
        SYSTEMTIME t;
        GetLocalTime(&t);
        fprintf(f, "%04d-%02d-%02d %02d:%02d:%02d.%03d ", t.wYear, t.wMonth, t.wDay, t.wHour, t.wMinute,
                t.wSecond, t.wMilliseconds);
        va_list ap;
        va_start(ap, fmt);
        vfprintf(f, fmt, ap);
        va_end(ap);
        fputc('\n', f);
        fclose(f);
    }
    LeaveCriticalSection(&log_lock);
}

static char *trim(char *s) {
    while (*s == ' ' || *s == '\t')
        s++;
    char *e = s + strlen(s);
    while (e > s && (e[-1] == ' ' || e[-1] == '\t' || e[-1] == '\r' || e[-1] == '\n'))
        *--e = 0;
    return s;
}

static void ensure_trailing_slash(char *url, size_t cap) {
    size_t n = strlen(url);
    if (n && url[n - 1] != '/' && n + 1 < cap) {
        url[n] = '/';
        url[n + 1] = 0;
    }
}

static void read_ini(void) {
    char path[MAX_PATH + 32];
    snprintf(path, sizeof path, "%sacademic.ini", base_dir);
    FILE *f = fopen(path, "r");
    if (!f)
        return;
    char line[1024];
    while (fgets(line, sizeof line, f)) {
        char *s = trim(line);
        if (!*s || *s == ';' || *s == '#' || *s == '[')
            continue;
        char *eq = strchr(s, '=');
        if (!eq)
            continue;
        *eq = 0;
        char *key = trim(s), *val = trim(eq + 1);
        char *comment = strchr(val, ';');
        if (comment) {
            *comment = 0;
            val = trim(val);
        }
        if (!_stricmp(key, "server"))
            snprintf(cfg.server, sizeof cfg.server, "%s", val);
        else if (!_stricmp(key, "news"))
            snprintf(cfg.news, sizeof cfg.news, "%s", val);
        else if (!_stricmp(key, "log"))
            cfg.log = atoi(val);
        else if (!_stricmp(key, "insecure"))
            cfg.insecure = atoi(val);
    }
    fclose(f);
}

static void load_config(void) {
    read_ini();
    if (!cfg.server[0])
        snprintf(cfg.server, sizeof cfg.server, "%s", DEFAULT_SERVER);
    ensure_trailing_slash(cfg.server, sizeof cfg.server);
    if (!cfg.news[0]) {
        /* The embedded browser (Chrome 17) can't do modern TLS: default to plain HTTP. */
        if (!_strnicmp(cfg.server, "https://", 8))
            snprintf(cfg.news, sizeof cfg.news, "http://%s", cfg.server + 8);
        else
            snprintf(cfg.news, sizeof cfg.news, "%s", cfg.server);
    }
    ensure_trailing_slash(cfg.news, sizeof cfg.news);
}

/* ------------------------------------------------------------------ embedded-browser news URL */

/*
 * The game copies its news base URL out of .rdata with a hard-coded length (44), so the
 * replacement must be exactly that long. Pad with "./" path segments (which browsers collapse),
 * fixing odd lengths by spelling the port out with leading zeros.
 */
static int build_padded(const char *url, size_t want, char *out) {
    const char *hostp = strstr(url, "://");
    if (!hostp)
        return 0;
    hostp += 3;
    const char *path = strchr(hostp, '/');
    if (!path)
        return 0;
    size_t schemelen = hostp - url, hostlen = path - hostp;
    int has_port = memchr(hostp, ':', hostlen) != NULL;
    const char *defport = !_strnicmp(url, "https", 5) ? "443" : "80";
    for (int zeros = -1; zeros < 4; zeros++) {
        char base[600];
        if (zeros < 0)
            snprintf(base, sizeof base, "%s", url);
        else if (has_port)
            break;
        else
            snprintf(base, sizeof base, "%.*s:%.*s%s%s", (int)(schemelen + hostlen), url, zeros, "000", defport, path);
        size_t len = strlen(base);
        if (len > want || (want - len) % 2)
            continue;
        strcpy(out, base);
        for (size_t i = 0; i < (want - len) / 2; i++)
            strcat(out, "./");
        return 1;
    }
    return 0;
}

static void patch_news_url(void) {
    const size_t len = sizeof ORIG_NEWS - 1;
    char replacement[600];
    if (!build_padded(cfg.news, len, replacement)) {
        alog("news URL '%s' is longer than %u characters; News page not redirected", cfg.news, (unsigned)len);
        return;
    }
    HMODULE exe = GetModuleHandleA(NULL);
    IMAGE_NT_HEADERS *nt = (IMAGE_NT_HEADERS *)((char *)exe + ((IMAGE_DOS_HEADER *)exe)->e_lfanew);
    IMAGE_SECTION_HEADER *sec = IMAGE_FIRST_SECTION(nt);
    int patched = 0;
    for (int i = 0; i < nt->FileHeader.NumberOfSections; i++, sec++) {
        if (memcmp(sec->Name, ".rdata", 7))
            continue;
        char *p = (char *)exe + sec->VirtualAddress, *end = p + sec->Misc.VirtualSize - len - 1;
        for (; p < end; p++) {
            if (memcmp(p, ORIG_NEWS, len + 1))
                continue;
            DWORD old;
            if (VirtualProtect(p, len, PAGE_READWRITE, &old)) {
                memcpy(p, replacement, len);
                VirtualProtect(p, len, old, &old);
                patched++;
                snprintf(patched_news, sizeof patched_news, "%s", replacement);
            }
        }
    }
    alog("news page base: %s (%d patched)", replacement, patched);
}

/* ------------------------------------------------------------------ helpers */

static char *dupn(const char *s, size_t n) {
    char *d = malloc(n + 1);
    if (d) {
        memcpy(d, s, n);
        d[n] = 0;
    }
    return d;
}

/* localhost, 127.x.x.x or ::1: plain HTTP to these never leaves the machine. */
static int is_local(const wchar_t *host) {
    return !_wcsicmp(host, L"localhost") || !wcsncmp(host, L"127.", 4) || !wcscmp(host, L"::1") ||
           !wcscmp(host, L"[::1]");
}

static char *rewrite_url(const char *url) {
    /* The game also builds its libcurl news requests from the patched news base. */
    const char *bases[] = {ORIG_SERVER, ORIG_NEWS, patched_news};
    for (int i = 0; i < 3; i++) {
        size_t n = strlen(bases[i]);
        if (n && !_strnicmp(url, bases[i], n)) {
            size_t total = strlen(cfg.server) + strlen(url + n) + 1;
            char *out = malloc(total);
            if (out)
                snprintf(out, total, "%s%s", cfg.server, url + n);
            return out;
        }
    }
    return _strdup(url);
}

static wchar_t *widen(const char *s, int n) {
    int wn = MultiByteToWideChar(CP_UTF8, 0, s, n, NULL, 0);
    wchar_t *w = malloc((wn + 1) * sizeof *w);
    if (w) {
        MultiByteToWideChar(CP_UTF8, 0, s, n, w, wn);
        w[wn] = 0;
    }
    return w;
}

static void set_error(CURL *c, const char *msg) {
    if (c->errorbuf)
        snprintf(c->errorbuf, CURL_ERROR_SIZE, "%s", msg);
}

static CURLcode map_error(DWORD err) {
    switch (err) {
    case ERROR_WINHTTP_TIMEOUT:
        return CURLE_OPERATION_TIMEDOUT;
    case ERROR_WINHTTP_NAME_NOT_RESOLVED:
        return CURLE_COULDNT_RESOLVE_HOST;
    case ERROR_WINHTTP_CANNOT_CONNECT:
    case ERROR_WINHTTP_CONNECTION_ERROR:
        return CURLE_COULDNT_CONNECT;
    case ERROR_WINHTTP_SECURE_FAILURE:
        return CURLE_SSL_CONNECT_ERROR;
    case ERROR_WINHTTP_UNRECOGNIZED_SCHEME:
        return CURLE_UNSUPPORTED_PROTOCOL;
    case ERROR_WINHTTP_INVALID_URL:
        return CURLE_URL_MALFORMAT;
    default:
        return CURLE_RECV_ERROR;
    }
}

/* Builds a multipart/form-data body the way libcurl does. */
static char *build_form(struct curl_httppost *form, const char *boundary, size_t *outlen) {
    size_t cap = 64, blen = strlen(boundary);
    for (struct curl_httppost *p = form; p; p = p->next)
        cap += blen + strlen(p->name) + p->length + 64;
    char *body = malloc(cap), *w = body;
    if (!body)
        return NULL;
    for (struct curl_httppost *p = form; p; p = p->next) {
        w += sprintf(w, "--%s\r\nContent-Disposition: form-data; name=\"%s\"\r\n\r\n", boundary, p->name);
        memcpy(w, p->contents, p->length);
        w += p->length;
        w += sprintf(w, "\r\n");
    }
    w += sprintf(w, "--%s--\r\n", boundary);
    *outlen = w - body;
    return body;
}

/* ------------------------------------------------------------------ exported libcurl functions */

EXPORT CURLcode curl_global_init(long flags) {
    (void)flags;
    if (!session) {
        session = WinHttpOpen(L"Academic/1.0", WINHTTP_ACCESS_TYPE_DEFAULT_PROXY, WINHTTP_NO_PROXY_NAME,
                              WINHTTP_NO_PROXY_BYPASS, 0);
        if (!session)
            return CURLE_FAILED_INIT;
        /* Windows 7 needs TLS 1.2 enabled explicitly; TLS 1.3 is refused where unsupported. */
        DWORD protocols = WINHTTP_FLAG_SECURE_PROTOCOL_TLS1_2 | 0x00002000 /* TLS1_3 */;
        if (!WinHttpSetOption(session, WINHTTP_OPTION_SECURE_PROTOCOLS, &protocols, sizeof protocols)) {
            protocols = WINHTTP_FLAG_SECURE_PROTOCOL_TLS1_2;
            WinHttpSetOption(session, WINHTTP_OPTION_SECURE_PROTOCOLS, &protocols, sizeof protocols);
        }
    }
    return CURLE_OK;
}

EXPORT void curl_global_cleanup(void) {
    if (session) {
        WinHttpCloseHandle(session);
        session = NULL;
    }
}

EXPORT CURL *curl_easy_init(void) {
    if (!session && curl_global_init(0) != CURLE_OK)
        return NULL;
    CURL *c = calloc(1, sizeof *c);
    if (c)
        c->timeout_s = 0;
    return c;
}

EXPORT void curl_easy_cleanup(CURL *c) {
    if (c) {
        free(c->url);
        free(c);
    }
}

EXPORT CURLcode curl_easy_setopt(CURL *c, int option, ...) {
    if (!c)
        return CURLE_BAD_FUNCTION_ARGUMENT;
    va_list ap;
    va_start(ap, option);
    CURLcode rc = CURLE_OK;
    switch (option) {
    case CURLOPT_URL: {
        const char *url = va_arg(ap, const char *);
        free(c->url);
        c->url = url ? _strdup(url) : NULL;
        break;
    }
    case CURLOPT_TIMEOUT:
        c->timeout_s = va_arg(ap, long);
        break;
    case CURLOPT_HTTPHEADER:
        c->headers = va_arg(ap, struct curl_slist *);
        break;
    case CURLOPT_HTTPPOST:
        c->form = va_arg(ap, struct curl_httppost *);
        break;
    case CURLOPT_WRITEFUNCTION:
        c->writefn = va_arg(ap, write_fn);
        break;
    case CURLOPT_WRITEDATA:
        c->writedata = va_arg(ap, void *);
        break;
    case CURLOPT_ERRORBUFFER:
        c->errorbuf = va_arg(ap, char *);
        break;
    case CURLOPT_NOSIGNAL:
    case CURLOPT_CAINFO: /* certificates come from the Windows store instead */
        (void)va_arg(ap, void *);
        break;
    default:
        alog("ignored curl option %d", option);
        rc = CURLE_UNKNOWN_OPTION;
    }
    va_end(ap);
    return rc;
}

EXPORT CURLcode curl_easy_getinfo(CURL *c, int info, ...) {
    if (!c || info != CURLINFO_RESPONSE_CODE)
        return CURLE_BAD_FUNCTION_ARGUMENT;
    va_list ap;
    va_start(ap, info);
    long *out = va_arg(ap, long *);
    va_end(ap);
    if (out)
        *out = c->response_code;
    return CURLE_OK;
}

EXPORT CURLcode curl_easy_perform(CURL *c) {
    if (!c || !c->url)
        return CURLE_URL_MALFORMAT;
    c->response_code = 0;
    char *url = rewrite_url(c->url);
    wchar_t *wurl = url ? widen(url, -1) : NULL;
    HINTERNET conn = NULL, req = NULL;
    char *body = NULL, *headers = NULL;
    wchar_t *wheaders = NULL;
    size_t received = 0;
    CURLcode rc = CURLE_OK;
    DWORD err = 0;

    URL_COMPONENTS uc;
    memset(&uc, 0, sizeof uc);
    uc.dwStructSize = sizeof uc;
    wchar_t host[256], path[2048];
    uc.lpszHostName = host;
    uc.dwHostNameLength = ARRAYSIZE(host);
    uc.lpszUrlPath = path;
    uc.dwUrlPathLength = ARRAYSIZE(path);
    uc.dwSchemeLength = 1;
    uc.dwExtraInfoLength = 1; /* query string stays attached to the path */
    if (!wurl || !WinHttpCrackUrl(wurl, 0, 0, &uc)) {
        rc = CURLE_URL_MALFORMAT;
        set_error(c, "malformed URL");
        goto done;
    }
    if (uc.lpszExtraInfo && uc.dwExtraInfoLength)
        wcsncat(path, uc.lpszExtraInfo, ARRAYSIZE(path) - wcslen(path) - 1);
    int https = uc.nScheme == INTERNET_SCHEME_HTTPS;
    if (!https && !is_local(host)) {
        /* Game requests carry passwords and session keys: never send them unencrypted. */
        rc = CURLE_UNSUPPORTED_PROTOCOL;
        set_error(c, "plain HTTP is only allowed to this machine; use https://");
        alog("refused %s: plain HTTP to a remote server", url);
        goto done;
    }

    conn = WinHttpConnect(session, host, uc.nPort, 0);
    req = conn ? WinHttpOpenRequest(conn, c->form ? L"POST" : L"GET", path, NULL, WINHTTP_NO_REFERER,
                                    WINHTTP_DEFAULT_ACCEPT_TYPES, https ? WINHTTP_FLAG_SECURE : 0)
               : NULL;
    if (!req) {
        err = GetLastError();
        goto fail;
    }
    int ms = c->timeout_s > 0 ? (int)c->timeout_s * 1000 : 0;
    if (ms)
        WinHttpSetTimeouts(req, ms, ms, ms, ms);
    if (https && cfg.insecure) {
        DWORD flags = SECURITY_FLAG_IGNORE_UNKNOWN_CA | SECURITY_FLAG_IGNORE_CERT_CN_INVALID |
                      SECURITY_FLAG_IGNORE_CERT_DATE_INVALID | SECURITY_FLAG_IGNORE_CERT_WRONG_USAGE;
        WinHttpSetOption(req, WINHTTP_OPTION_SECURITY_FLAGS, &flags, sizeof flags);
    }

    /* Headers: the game sends "Expect:" (libcurl's way to suppress a header) and Accept-Language. */
    size_t hcap = 128, hlen = 0;
    for (struct curl_slist *h = c->headers; h; h = h->next)
        hcap += strlen(h->data) + 2;
    headers = malloc(hcap);
    if (!headers) {
        rc = CURLE_OUT_OF_MEMORY;
        goto done;
    }
    headers[0] = 0;
    for (struct curl_slist *h = c->headers; h; h = h->next) {
        const char *colon = strchr(h->data, ':');
        if (colon && colon[1] == 0)
            continue; /* "Name:" with no value removes the header in libcurl */
        hlen += sprintf(headers + hlen, "%s\r\n", h->data);
    }

    size_t bodylen = 0;
    if (c->form) {
        char boundary[48];
        snprintf(boundary, sizeof boundary, "------------------------%08lx%08lx", (unsigned long)GetTickCount(),
                 (unsigned long)(rand() * 65536u + rand()));
        body = build_form(c->form, boundary, &bodylen);
        if (!body) {
            rc = CURLE_OUT_OF_MEMORY;
            goto done;
        }
        char *grown = realloc(headers, hlen + 128);
        if (!grown) {
            rc = CURLE_OUT_OF_MEMORY;
            goto done;
        }
        headers = grown;
        hlen += sprintf(headers + hlen, "Content-Type: multipart/form-data; boundary=%s\r\n", boundary);
    }
    wheaders = widen(headers, -1);
    if (!WinHttpSendRequest(req, wheaders && *wheaders ? wheaders : WINHTTP_NO_ADDITIONAL_HEADERS, (DWORD)-1L,
                            body ? body : WINHTTP_NO_REQUEST_DATA, (DWORD)bodylen, (DWORD)bodylen, 0) ||
        !WinHttpReceiveResponse(req, NULL)) {
        err = GetLastError();
        goto fail;
    }
    DWORD code = 0, size = sizeof code;
    WinHttpQueryHeaders(req, WINHTTP_QUERY_STATUS_CODE | WINHTTP_QUERY_FLAG_NUMBER, WINHTTP_HEADER_NAME_BY_INDEX,
                        &code, &size, WINHTTP_NO_HEADER_INDEX);
    c->response_code = (long)code;

    for (;;) {
        DWORD avail = 0, got = 0;
        if (!WinHttpQueryDataAvailable(req, &avail)) {
            err = GetLastError();
            goto fail;
        }
        if (!avail)
            break;
        char *chunk = malloc(avail);
        if (!chunk) {
            rc = CURLE_OUT_OF_MEMORY;
            goto done;
        }
        if (!WinHttpReadData(req, chunk, avail, &got)) {
            err = GetLastError();
            free(chunk);
            goto fail;
        }
        received += got;
        if (got && c->writefn && c->writefn(chunk, 1, got, c->writedata) != got) {
            free(chunk);
            rc = CURLE_WRITE_ERROR;
            set_error(c, "write callback aborted");
            goto done;
        }
        free(chunk);
    }
    goto done;

fail:
    rc = map_error(err);
    {
        char msg[96];
        snprintf(msg, sizeof msg, "WinHTTP error %lu", (unsigned long)err);
        set_error(c, msg);
    }
done:
    alog("%s %s -> %ld, %u bytes, rc=%d%s", c->form ? "POST" : "GET", url ? url : c->url, c->response_code,
         (unsigned)received, rc, err ? " (WinHTTP error)" : "");
    if (req)
        WinHttpCloseHandle(req);
    if (conn)
        WinHttpCloseHandle(conn);
    free(wheaders);
    free(headers);
    free(body);
    free(wurl);
    free(url);
    return rc;
}

EXPORT CURLFORMcode curl_formadd(struct curl_httppost **first, struct curl_httppost **last, ...) {
    va_list ap;
    va_start(ap, last);
    const char *name = NULL, *contents = NULL;
    long length = -1;
    CURLFORMcode rc = CURL_FORMADD_OK;
    for (int opt; (opt = va_arg(ap, int)) != CURLFORM_END;) {
        if (opt == CURLFORM_COPYNAME)
            name = va_arg(ap, const char *);
        else if (opt == CURLFORM_COPYCONTENTS)
            contents = va_arg(ap, const char *);
        else if (opt == CURLFORM_CONTENTSLENGTH)
            length = va_arg(ap, long);
        else {
            alog("unsupported formadd option %d", opt);
            rc = CURL_FORMADD_UNKNOWN_OPTION;
            break;
        }
    }
    va_end(ap);
    if (rc != CURL_FORMADD_OK)
        return rc;
    if (!name || !contents)
        return CURL_FORMADD_INCOMPLETE;
    struct curl_httppost *p = calloc(1, sizeof *p);
    size_t n = length >= 0 ? (size_t)length : strlen(contents);
    if (!p || !(p->name = _strdup(name)) || !(p->contents = dupn(contents, n))) {
        if (p) {
            free(p->name);
            free(p);
        }
        return CURL_FORMADD_MEMORY;
    }
    p->length = n;
    if (*last)
        (*last)->next = p;
    else
        *first = p;
    *last = p;
    return CURL_FORMADD_OK;
}

EXPORT void curl_formfree(struct curl_httppost *form) {
    while (form) {
        struct curl_httppost *next = form->next;
        free(form->name);
        free(form->contents);
        free(form);
        form = next;
    }
}

EXPORT struct curl_slist *curl_slist_append(struct curl_slist *list, const char *s) {
    struct curl_slist *node = calloc(1, sizeof *node);
    if (!node || !(node->data = _strdup(s))) {
        free(node);
        return NULL;
    }
    if (!list)
        return node;
    struct curl_slist *tail = list;
    while (tail->next)
        tail = tail->next;
    tail->next = node;
    return list;
}

EXPORT void curl_slist_free_all(struct curl_slist *list) {
    while (list) {
        struct curl_slist *next = list->next;
        free(list->data);
        free(list);
        list = next;
    }
}

/* ------------------------------------------------------------------ entry point */

BOOL WINAPI DllMain(HINSTANCE inst, DWORD reason, LPVOID reserved) {
    (void)inst;
    (void)reserved;
    if (reason == DLL_PROCESS_ATTACH) {
        InitializeCriticalSection(&log_lock);
        /* academic.ini and academic.log live next to the game's exe. */
        DWORD n = GetModuleFileNameA(NULL, base_dir, MAX_PATH);
        while (n && base_dir[n - 1] != '\\')
            n--;
        base_dir[n] = 0;
        load_config();
        alog("Academic client loaded; server = %s", cfg.server);
        /* .rdata is not encrypted by the game's DRM wrapper, so this works before the game starts. */
        patch_news_url();
    }
    return TRUE;
}
