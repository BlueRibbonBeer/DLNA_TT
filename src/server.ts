import express from 'express';
import http from 'http';
import {Server as SocketServer} from 'socket.io';
import {Server as SsdpServer} from 'node-ssdp';
import path from 'path';
import fs from 'fs';
import os from 'os';
import {execFile} from 'child_process';
import xml2js from 'xml2js';
import {getDescriptionXml, AVTransportXml, ConnectionManagerXml} from './xml';
import {Downloader} from './downloader';

// Helper to get all active IPv4 interfaces
function getAllIps(): { name: string; address: string }[] {
    const list: { name: string; address: string }[] = [];
    const interfaces = os.networkInterfaces();
    for (const name of Object.keys(interfaces)) {
        for (const net of interfaces[name] || []) {
            if (net.family === 'IPv4' && !net.internal) {
                list.push({name, address: net.address});
            }
        }
    }
    return list;
}

// Helper to get local IP
function getLocalIp(selectedIp?: string): string {
    const ips = getAllIps();

    if (selectedIp) {
        const found = ips.find(item => item.address === selectedIp);
        if (found) return selectedIp;
        console.warn(`[Server] Provided IP ${selectedIp} was not found on active interfaces. Trying to auto-detect...`);
    }

    const priorityIps = ips.filter(item => {
        const name = item.name.toLowerCase();
        const addr = item.address;
        const isVirtual = name.includes('virtual') || name.includes('vbox') ||
            name.includes('vmware') || name.includes('hyper-v') ||
            name.includes('wsl') || name.includes('vethernet') ||
            name.includes('tailscale') || name.includes('zerotier') ||
            name.includes('loopback') || name.includes('host-only');

        const isCommonPrivateRange = addr.startsWith('192.168.') || addr.startsWith('10.');
        const isProxyRange = addr.startsWith('198.18.');

        return !isVirtual && !isProxyRange && isCommonPrivateRange;
    });

    if (priorityIps.length > 0 && priorityIps[0]) {
        return priorityIps[0].address;
    }

    const fallbackIps = ips.filter(item => !item.address.startsWith('198.18.'));
    if (fallbackIps.length > 0 && fallbackIps[0]) {
        return fallbackIps[0].address;
    }

    return ips[0]?.address || '127.0.0.1';
}

// Parse arguments
let argIp: string | undefined = undefined;
const args = process.argv.slice(2);
const ipIndex = args.indexOf('--ip');
if (ipIndex !== -1 && args[ipIndex + 1]) {
    argIp = args[ipIndex + 1];
} else if (args[0] && !args[0].startsWith('-')) {
    argIp = args[0];
}

const PORT = 38200;
const UUID = 'f47ac10b-58cc-4372-a567-0e02b2c3d479'; // Static UUID for testing
const settingsFilePath = path.join(__dirname, '../settings.json');
const defaultDownloadDir = path.join(__dirname, '../downloads');

interface AppSettings {
    selectedIp?: string | undefined;
    downloadDir?: string | undefined;
}

function loadSettings(): AppSettings {
    try {
        if (fs.existsSync(settingsFilePath)) {
            const raw = fs.readFileSync(settingsFilePath, 'utf8');
            const parsed = JSON.parse(raw);
            if (parsed && typeof parsed === 'object') {
                return {
                    selectedIp: typeof parsed.selectedIp === 'string' ? parsed.selectedIp : undefined,
                    downloadDir: typeof parsed.downloadDir === 'string' ? parsed.downloadDir : undefined
                };
            }
        }
    } catch (err: any) {
        console.warn(`[Settings] Failed to load settings.json: ${err.message}`);
    }
    return {};
}

function saveSettingsToDisk(settings: AppSettings): void {
    try {
        fs.writeFileSync(settingsFilePath, JSON.stringify(settings, null, 2), 'utf8');
    } catch (err: any) {
        console.error(`[Settings] Failed to save settings.json: ${err.message}`);
    }
}

const savedSettings = loadSettings();
let IP = getLocalIp(argIp || savedSettings.selectedIp);
let downloadDir = savedSettings.downloadDir && savedSettings.downloadDir.trim()
    ? path.resolve(savedSettings.downloadDir.trim())
    : defaultDownloadDir;
let ssdpServer: SsdpServer | null = null;

function startSsdpServer(bindIp: string): { ok: boolean; error?: string } {
    if (ssdpServer) {
        try {
            ssdpServer.stop();
        } catch (err: any) {
            console.warn(`[SSDP Server] Error stopping previous SSDP instance: ${err.message}`);
        }
        ssdpServer = null;
    }

    const nextSsdp = new SsdpServer({
        location: `http://${bindIp}:${PORT}/description.xml`,
        udn: `uuid:${UUID}`,
        allowWildcards: true,
        ssdpSig: 'OS/Windows/10.0 UPnP/1.0 DLNADOC/1.50'
    });

    nextSsdp.addUSN('upnp:rootdevice');
    nextSsdp.addUSN('urn:schemas-upnp-org:device:MediaRenderer:1');
    nextSsdp.addUSN('urn:schemas-upnp-org:service:AVTransport:1');
    nextSsdp.addUSN('urn:schemas-upnp-org:service:ConnectionManager:1');

    try {
        nextSsdp.start();
        ssdpServer = nextSsdp;
        console.log(`[SSDP Server] SSDP broadcast started on http://${bindIp}:${PORT}/description.xml`);
        return {ok: true};
    } catch (err: any) {
        console.error(`[SSDP Server] Failed to start SSDP broadcast: ${err.message}`);
        console.error(`[SSDP Server] Note: This is usually because Windows 'SSDP Discovery' service is running and occupying port 1900.`);
        console.error(`[SSDP Server] You can stop it by running 'net stop SSDPSRV' in Administrator Command Prompt.`);
        console.error(`[SSDP Server] Even without SSDP broadcast, you can still test pushing using the 'test-push.js' script.`);
        return {ok: false, error: err.message};
    }
}

console.log('[Server] Active IPv4 interfaces found:');
getAllIps().forEach(item => {
    const activeMark = item.address === IP ? ' *Selected*' : '';
    console.log(`  - ${item.name}: ${item.address}${activeMark}`);
});
console.log(`[Server] To bind a different interface, restart with: npm start -- <IP>`);

const app = express();
const server = http.createServer(app);
const io = new SocketServer(server, {
    cors: {
        origin: '*',
    }
});

// Middleware to parse text/xml body since UPnP control requests are SOAP (XML)
app.use(express.text({type: ['text/xml', 'application/xml', 'text/plain']}));

// Serve frontend static files
const publicDir = path.join(__dirname, '../public');
app.use(express.static(publicDir));

app.use('/media', (req, res, next) => {
    express.static(downloadDir)(req, res, next);
});

function parseTimeToSeconds(timeStr: string): number {
    if (!timeStr) return 0;
    timeStr = timeStr.trim();

    if (timeStr.includes(':')) {
        const parts = timeStr.split(':');
        if (parts.length === 3) {
            const h = parseFloat(parts[0] || '0');
            const m = parseFloat(parts[1] || '0');
            const s = parseFloat(parts[2] || '0');
            return h * 3600 + m * 60 + s;
        } else if (parts.length === 2) {
            const m = parseFloat(parts[0] || '0');
            const s = parseFloat(parts[1] || '0');
            return m * 60 + s;
        }
    }

    const num = parseFloat(timeStr);
    if (!isNaN(num)) {
        if (num > 10000) {
            return num / 1000;
        }
        return num;
    }

    return 0;
}

function formatSecondsToTime(seconds: number): string {
    if (isNaN(seconds) || seconds < 0) return '00:00:00';
    const h = Math.floor(seconds / 3600);
    const m = Math.floor((seconds % 3600) / 60);
    const s = Math.floor(seconds % 60);
    const pad = (n: number) => String(n).padStart(2, '0');
    return `${pad(h)}:${pad(m)}:${pad(s)}`;
}

function escapeXml(unsafe: string): string {
    return unsafe
        .replace(/&/g, '&amp;')
        .replace(/</g, '&lt;')
        .replace(/>/g, '&gt;')
        .replace(/"/g, '&quot;')
        .replace(/'/g, '&apos;');
}

// Keep track of current media rendering states
let currentMedia = {
    uri: '',
    title: 'No media loaded',
    state: 'STOPPED',
    metadata: ''
};

let nextMedia = {
    uri: '',
    title: '',
    metadata: ''
};

let playerProgress = {
    currentTime: 0,
    duration: 0
};

// DLNA Eventing (GENA SUBSCRIBE) tracking
interface DLNASubscription {
    sid: string;
    callbackUrl: string;
    seq: number;
    timeout: number;
}

let subscriptions = new Map<string, DLNASubscription>();

// Initialize Downloader
const downloader = new Downloader(downloadDir, (tasks) => {
    io.emit('tasks', tasks);
});

// Helper to send UPnP GENA NOTIFY using native http.request (GENA requires HTTP method NOTIFY, not POST)
function sendGenaNotify(targetUrl: string, body: string, sid: string, seq: number): Promise<number> {
    return new Promise((resolve, reject) => {
        const parsed = new URL(targetUrl);
        const bodyBuf = Buffer.from(body, 'utf8');
        let tcpConnected = false;
        const req = http.request({
            hostname: parsed.hostname,
            port: parsed.port || 80,
            path: `${parsed.pathname}${parsed.search}`,
            method: 'NOTIFY',
            headers: {
                'Host': parsed.host,
                'Content-Type': 'text/xml; charset="utf-8"',
                'Content-Length': bodyBuf.length,
                'NT': 'upnp:event',
                'NTS': 'upnp:propchange',
                'SID': sid,
                'SEQ': String(seq),
                'Connection': 'close'
            },
            timeout: 5000
        }, (res) => {
            res.resume(); // drain response
            const status = res.statusCode || 0;
            if (status >= 200 && status < 300) {
                resolve(status);
            } else {
                reject(new Error(`HTTP ${status}`));
            }
        });

        req.on('socket', (sock) => {
            sock.on('connect', () => {
                tcpConnected = true;
            });
        });
        req.on('timeout', () => {
            req.destroy(new Error(`Request timeout (tcpConnected=${tcpConnected})`));
        });
        req.on('error', (err) => {
            reject(err);
        });

        req.write(bodyBuf);
        req.end();
    });
}

// Helper to broadcast NOTIFY LastChange to all subscribed phones
async function notifySubscribers() {
    if (subscriptions.size === 0) return;

    const escapedMetadata = escapeXml(currentMedia.metadata || '');
    const escapedNextMetadata = escapeXml(nextMedia.metadata || '');
    const escapedUri = escapeXml(currentMedia.uri || '');
    const escapedNextUri = escapeXml(nextMedia.uri || '');

    const relTime = formatSecondsToTime(playerProgress.currentTime);
    const duration = formatSecondsToTime(playerProgress.duration);

    const innerEventXml = `<Event xmlns="urn:schemas-upnp-org:metadata-1-0/AVT/">
  <InstanceID val="0">
    <TransportState val="${currentMedia.state}"/>
    <TransportStatus val="OK"/>
    <AVTransportURI val="${escapedUri}"/>
    <AVTransportURIMetaData val="${escapedMetadata}"/>
    <NextAVTransportURI val="${escapedNextUri}"/>
    <NextAVTransportURIMetaData val="${escapedNextMetadata}"/>
    <CurrentTrackURI val="${escapedUri}"/>
    <CurrentTrackMetaData val="${escapedMetadata}"/>
    <CurrentTrackDuration val="${duration}"/>
    <RelativeTimePosition val="${relTime}"/>
    <AbsoluteTimePosition val="${relTime}"/>
  </InstanceID>
</Event>`;

    // XML body for NOTIFY (LastChange content must be XML-escaped once more as an element text node)
    const notifyBody = `<?xml version="1.0" encoding="utf-8"?>
<e:propertyset xmlns:e="urn:schemas-upnp-org:event-1-0">
  <e:property>
    <LastChange>${escapeXml(innerEventXml)}</LastChange>
  </e:property>
</e:propertyset>`;

    for (const [sid, sub] of subscriptions.entries()) {
        try {
            // Callback can contain multiple URLs, take the first one
            const url = sub.callbackUrl.replace(/[<>]/g, '').split(',')[0]?.trim();
            if (!url) continue;

            const seq = sub.seq++;
            const status = await sendGenaNotify(url, notifyBody, sid, seq);
            console.log(`[DLNA Eventing] NOTIFY OK (${status}) -> ${url} [state=${currentMedia.state}, seq=${seq}]`);
        } catch (e: any) {
            const msg = e?.message || String(e);
            console.log(`[DLNA Eventing] Failed to notify subscriber ${sid} (${msg}).`);
            // Only remove subscription if connection was refused or subscription rejected (412)
            if (msg.includes('ECONNREFUSED') || msg.includes('EHOSTUNREACH') || msg.includes('HTTP 412')) {
                subscriptions.delete(sid);
            }
        }
    }
}

// DLNA XML descriptions routing
app.get('/description.xml', (req, res) => {
    res.type('text/xml');
    res.send(getDescriptionXml(IP, PORT, UUID));
});

app.get('/xml/AVTransport.xml', (req, res) => {
    res.type('text/xml');
    res.send(AVTransportXml);
});

app.get('/xml/ConnectionManager.xml', (req, res) => {
    res.type('text/xml');
    res.send(ConnectionManagerXml);
});

// Fake empty 1x1 png for icon
app.get('/icon.png', (req, res) => {
    const img = Buffer.from('iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNkYAAAAAYAAjCB0C8AAAAASUVORK5CYII=', 'base64');
    res.writeHead(200, {
        'Content-Type': 'image/png',
        'Content-Length': img.length
    });
    res.end(img);
});

// UPnP Event Subscription Routing (GENA SUBSCRIBE)
app.all('/upnp/event/AVTransport', (req, res) => {
    const method = req.method.toUpperCase();

    if (method === 'SUBSCRIBE') {
        const callback = req.headers.callback as string || '';
        const nt = req.headers.nt as string || '';
        let sid = req.headers.sid as string || '';

        // If new subscription
        if (!sid && callback) {
            sid = `uuid:${Math.random().toString(36).substring(2, 15)}-${Math.random().toString(36).substring(2, 15)}`;
            subscriptions.set(sid, {
                sid,
                callbackUrl: callback,
                seq: 0,
                timeout: 1800
            });
            console.log(`[DLNA Eventing] New Subscription: ${sid} -> ${callback}`);
        } else if (sid) {
            // Subscription Renewal
            const sub = subscriptions.get(sid);
            if (sub) {
                sub.seq = 0; // Reset seq
                console.log(`[DLNA Eventing] Subscription Renewed: ${sid}`);
            } else {
                res.status(412).send('Precondition Failed');
                return;
            }
        } else {
            res.status(400).send('Bad Request');
            return;
        }

        res.set({
            'DATE': new Date().toUTCString(),
            'SERVER': 'OS/Windows/10.0 UPnP/1.0 DLNADOC/1.50',
            'SID': sid,
            'TIMEOUT': 'Second-1800',
            'CONTENT-LENGTH': '0'
        });
        res.status(200).end();

        // Trigger initial notification
        setTimeout(() => notifySubscribers(), 100);

    } else if (method === 'UNSUBSCRIBE') {
        const sid = req.headers.sid as string || '';
        if (sid && subscriptions.has(sid)) {
            subscriptions.delete(sid);
            console.log(`[DLNA Eventing] Unsubscription: ${sid}`);
            res.status(200).end();
        } else {
            res.status(412).send('Precondition Failed');
        }
    } else {
        res.status(405).send('Method Not Allowed');
    }
});

// UPnP Control Endpoint for ConnectionManager
app.post('/upnp/control/ConnectionManager', (req, res) => {
    const rawSoapAction = req.headers.soapaction || '';
    const soapAction = (Array.isArray(rawSoapAction) ? rawSoapAction[0] : rawSoapAction) || '';

    let xmlResponse = '';
    if (soapAction.includes('GetProtocolInfo')) {
        xmlResponse = `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">
  <s:Body>
    <u:GetProtocolInfoResponse xmlns:u="urn:schemas-upnp-org:service:ConnectionManager:1">
      <Source></Source>
      <Sink>http-get:*:audio/mpeg:*,http-get:*:audio/mp4:*,http-get:*:audio/x-ms-wma:*,http-get:*:audio/wav:*,http-get:*:audio/ogg:*,http-get:*:audio/flac:*,http-get:*:video/mp4:*,http-get:*:video/x-msvideo:*,http-get:*:video/x-matroska:*,http-get:*:video/quicktime:*</Sink>
    </u:GetProtocolInfoResponse>
  </s:Body>
</s:Envelope>`;
    } else if (soapAction.includes('GetCurrentConnectionIDs')) {
        xmlResponse = `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">
  <s:Body>
    <u:GetCurrentConnectionIDsResponse xmlns:u="urn:schemas-upnp-org:service:ConnectionManager:1">
      <ConnectionIDs>0</ConnectionIDs>
    </u:GetCurrentConnectionIDsResponse>
  </s:Body>
</s:Envelope>`;
    } else {
        xmlResponse = `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">
  <s:Body>
    <s:Fault>
      <faultcode>s:Client</faultcode>
      <faultstring>UPnPError</faultstring>
      <detail>
        <UPnPError xmlns="urn:schemas-upnp-org:control-1-0">
          <errorCode>401</errorCode>
          <errorDescription>Invalid Action</errorDescription>
        </UPnPError>
      </detail>
    </s:Fault>
  </s:Body>
</s:Envelope>`;
    }
    res.type('text/xml; charset="utf-8"');
    res.set('EXT', '');
    res.send(xmlResponse);
});

// Helper to extract metadata details from DIDL XML
async function parseMetadata(metadataXml: string): Promise<{ title: string; creator?: string }> {
    if (!metadataXml || metadataXml.trim() === '') {
        return {title: 'Unknown Media'};
    }
    try {
        const parser = new xml2js.Parser({explicitArray: false, ignoreAttrs: true});
        const result = await parser.parseStringPromise(metadataXml);
        const item = result?.['DIDL-Lite']?.item || result?.item;
        if (item) {
            const title = item['dc:title'] || item['title'] || 'Unknown Media';
            const creator = item['dc:creator'] || item['creator'];
            return {title, creator};
        }
    } catch (e: any) {
        console.error('[Metadata Parser] Error parsing DIDL-Lite metadata:', e.message);
    }
    return {title: 'Unknown Media'};
}

let lastPollLogTime = 0;

// UPnP Control Endpoint for AVTransport
app.post('/upnp/control/AVTransport', async (req, res) => {
    const rawSoapAction = req.headers.soapaction || '';
    const soapAction = (Array.isArray(rawSoapAction) ? rawSoapAction[0] : rawSoapAction) || '';
    const bodyXml = req.body;
    if (!soapAction.includes('GetPositionInfo') && !soapAction.includes('GetTransportInfo')) {
        console.log(`[UPnP] AVTransport Action: ${soapAction}`);
    } else {
        const now = Date.now();
        if (now - lastPollLogTime > 3000) {
            lastPollLogTime = now;
            console.log(`[UPnP Poll] ${soapAction} | state=${currentMedia.state} pos=${formatSecondsToTime(playerProgress.currentTime)}/${formatSecondsToTime(playerProgress.duration)}`);
        }
    }

    let xmlResponse = '';

    try {
        const parser = new xml2js.Parser({
            explicitArray: false,
            tagNameProcessors: [xml2js.processors.stripPrefix]
        });
        const parsedBody = await parser.parseStringPromise(bodyXml);
        const envelope = parsedBody?.Envelope;
        const body = envelope?.Body;

        if (soapAction.includes('SetAVTransportURI')) {
            const actionNode = body?.SetAVTransportURI;
            const uri = actionNode?.CurrentURI || '';
            const metadataXml = actionNode?.CurrentURIMetaData || '';

            const metadata = await parseMetadata(metadataXml);
            console.log(`[UPnP] Push Request! URL: ${uri}`);
            console.log(`[UPnP] Push Metadata : ${JSON.stringify(metadata)}`);

            currentMedia.uri = uri;
            currentMedia.title = metadata.title;
            currentMedia.state = 'STOPPED';
            currentMedia.metadata = metadataXml;

            // Reset progress and stale preloaded next track for new media
            playerProgress.currentTime = 0;
            playerProgress.duration = 0;
            nextMedia = { uri: '', title: '', metadata: '' };

            // Start downloading in downloader
            if (uri) {
                let extension = '';
                try {
                    extension = path.extname(new URL(uri).pathname) || '';
                } catch {
                    extension = '';
                }
                let filename = metadata.title;
                if (extension && !filename.endsWith(extension)) {
                    filename += extension;
                } else if (!extension) {
                    filename += '.mp4';
                }

                downloader.addTask(uri, filename, metadata.creator);
            }

            io.emit('push-received', {
                url: uri,
                title: metadata.title,
                timestamp: new Date().toISOString()
            });

            io.emit('media-state', currentMedia);

            // Notify web player to change media / track
            io.emit('play-now', {
                url: uri,
                title: metadata.title
            });

            notifySubscribers();

            xmlResponse = `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">
  <s:Body>
    <u:SetAVTransportURIResponse xmlns:u="urn:schemas-upnp-org:service:AVTransport:1"/>
  </s:Body>
</s:Envelope>`;
        } else if (soapAction.includes('SetNextAVTransportURI')) {
            const actionNode = body?.SetNextAVTransportURI;
            const nextUri = actionNode?.NextURI || '';
            const nextMetadataXml = actionNode?.NextURIMetaData || '';

            if (!nextUri) {
                console.log('[UPnP] Cleared Next Song');
                nextMedia = { uri: '', title: '', metadata: '' };
            } else {
                const metadata = await parseMetadata(nextMetadataXml);
                console.log(`[UPnP] Queue Next Song: ${metadata.title} (${nextUri})`);

                nextMedia.uri = nextUri;
                nextMedia.title = metadata.title;
                nextMedia.metadata = nextMetadataXml;

                // Pre-download next song in background
                let extension = '';
                try {
                    extension = path.extname(new URL(nextUri).pathname) || '';
                } catch {
                    extension = '';
                }
                let filename = metadata.title;
                if (extension && !filename.endsWith(extension)) {
                    filename += extension;
                } else if (!extension) {
                    filename += '.mp4';
                }
                downloader.addTask(nextUri, filename, metadata.creator);
            }

            notifySubscribers();

            xmlResponse = `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">
  <s:Body>
    <u:SetNextAVTransportURIResponse xmlns:u="urn:schemas-upnp-org:service:AVTransport:1"/>
  </s:Body>
</s:Envelope>`;
        } else if (soapAction.includes('Next')) {
            if (nextMedia.uri) {
                console.log(`[UPnP] Next requested. Switching to: ${nextMedia.title}`);
                currentMedia.uri = nextMedia.uri;
                currentMedia.title = nextMedia.title;
                currentMedia.metadata = nextMedia.metadata;
                currentMedia.state = 'PLAYING';
                playerProgress.currentTime = 0;
                playerProgress.duration = 0;

                nextMedia = { uri: '', title: '', metadata: '' };

                io.emit('play-now', {
                    url: currentMedia.uri,
                    title: currentMedia.title,
                    auto: true
                });
                io.emit('media-state', currentMedia);
                notifySubscribers();
            }

            xmlResponse = `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">
  <s:Body>
    <u:NextResponse xmlns:u="urn:schemas-upnp-org:service:AVTransport:1"/>
  </s:Body>
</s:Envelope>`;
        } else if (soapAction.includes('Previous')) {
            xmlResponse = `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">
  <s:Body>
    <u:PreviousResponse xmlns:u="urn:schemas-upnp-org:service:AVTransport:1"/>
  </s:Body>
</s:Envelope>`;
        } else if (soapAction.includes('Play')) {
            currentMedia.state = 'PLAYING';
            io.emit('media-state', currentMedia);
            io.emit('dlna-play');
            notifySubscribers();

            xmlResponse = `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">
  <s:Body>
    <u:PlayResponse xmlns:u="urn:schemas-upnp-org:service:AVTransport:1"/>
  </s:Body>
</s:Envelope>`;
        } else if (soapAction.includes('Stop')) {
            currentMedia.state = 'STOPPED';
            io.emit('media-state', currentMedia);
            io.emit('dlna-stop');
            notifySubscribers();

            xmlResponse = `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">
  <s:Body>
    <u:StopResponse xmlns:u="urn:schemas-upnp-org:service:AVTransport:1"/>
  </s:Body>
</s:Envelope>`;
        } else if (soapAction.includes('Pause')) {
            currentMedia.state = 'PAUSED_PLAYBACK';
            io.emit('media-state', currentMedia);
            io.emit('dlna-pause');
            notifySubscribers();

            xmlResponse = `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">
  <s:Body>
    <u:PauseResponse xmlns:u="urn:schemas-upnp-org:service:AVTransport:1"/>
  </s:Body>
</s:Envelope>`;
        } else if (soapAction.includes('Seek')) {
            const actionNode = body?.Seek;
            const target = actionNode?.Target || '';
            const seconds = parseTimeToSeconds(target);
            console.log(`[UPnP] Seek requested to: ${target} (${seconds}s)`);

            io.emit('dlna-seek', seconds);

            // Update local cache
            playerProgress.currentTime = seconds;
            notifySubscribers();

            xmlResponse = `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">
  <s:Body>
    <u:SeekResponse xmlns:u="urn:schemas-upnp-org:service:AVTransport:1"/>
  </s:Body>
</s:Envelope>`;
        } else if (soapAction.includes('GetTransportInfo')) {
            xmlResponse = `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">
  <s:Body>
    <u:GetTransportInfoResponse xmlns:u="urn:schemas-upnp-org:service:AVTransport:1">
      <CurrentTransportState>${currentMedia.state}</CurrentTransportState>
      <CurrentTransportStatus>OK</CurrentTransportStatus>
      <CurrentSpeed>1</CurrentSpeed>
    </u:GetTransportInfoResponse>
  </s:Body>
</s:Envelope>`;
        } else if (soapAction.includes('GetPositionInfo')) {
            const relTime = formatSecondsToTime(playerProgress.currentTime);
            const duration = formatSecondsToTime(playerProgress.duration);
            xmlResponse = `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">
  <s:Body>
    <u:GetPositionInfoResponse xmlns:u="urn:schemas-upnp-org:service:AVTransport:1">
      <Track>1</Track>
      <TrackDuration>${duration}</TrackDuration>
      <TrackMetaData>${escapeXml(currentMedia.metadata || '')}</TrackMetaData>
      <TrackURI>${escapeXml(currentMedia.uri || '')}</TrackURI>
      <RelTime>${relTime}</RelTime>
      <AbsTime>${relTime}</AbsTime>
      <RelCount>0</RelCount>
      <AbsCount>0</AbsCount>
    </u:GetPositionInfoResponse>
  </s:Body>
</s:Envelope>`;
        } else if (soapAction.includes('GetMediaInfo')) {
            const duration = formatSecondsToTime(playerProgress.duration);
            xmlResponse = `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">
  <s:Body>
    <u:GetMediaInfoResponse xmlns:u="urn:schemas-upnp-org:service:AVTransport:1">
      <NrTracks>1</NrTracks>
      <MediaDuration>${duration}</MediaDuration>
      <CurrentURI>${escapeXml(currentMedia.uri || '')}</CurrentURI>
      <CurrentURIMetaData>${escapeXml(currentMedia.metadata || '')}</CurrentURIMetaData>
      <NextURI>${escapeXml(nextMedia.uri || '')}</NextURI>
      <NextURIMetaData>${escapeXml(nextMedia.metadata || '')}</NextURIMetaData>
      <PlayMedium>NETWORK</PlayMedium>
      <RecordMedium>NOT_IMPLEMENTED</RecordMedium>
      <WriteStatus>NOT_IMPLEMENTED</WriteStatus>
    </u:GetMediaInfoResponse>
  </s:Body>
</s:Envelope>`;
        } else {
            xmlResponse = `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">
  <s:Body>
    <s:Fault>
      <faultcode>s:Client</faultcode>
      <faultstring>UPnPError</faultstring>
      <detail>
        <UPnPError xmlns="urn:schemas-upnp-org:control-1-0">
          <errorCode>401</errorCode>
          <errorDescription>Invalid Action</errorDescription>
        </UPnPError>
      </detail>
    </s:Fault>
  </s:Body>
</s:Envelope>`;
        }
    } catch (err: any) {
        console.error('[UPnP] Error handling AVTransport soap request:', err.message);
        xmlResponse = `<?xml version="1.0" encoding="utf-8"?>
<s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/">
  <s:Body>
    <s:Fault>
      <faultcode>s:Client</faultcode>
      <faultstring>UPnPError</faultstring>
      <detail>
        <UPnPError xmlns="urn:schemas-upnp-org:control-1-0">
          <errorCode>501</errorCode>
          <errorDescription>Action Failed</errorDescription>
        </UPnPError>
      </detail>
    </s:Fault>
  </s:Body>
</s:Envelope>`;
    }

    res.type('text/xml; charset="utf-8"');
    res.set('EXT', '');
    res.send(xmlResponse);
});

// Socket.io Connection
io.on('connection', (socket) => {
    console.log('[Socket] Client connected');
    socket.emit('tasks', downloader.getTasks());
    socket.emit('media-state', currentMedia);
    socket.emit('network-interfaces', {
        interfaces: getAllIps(),
        currentIp: IP,
        port: PORT
    });
    socket.emit('settings', {
        selectedIp: IP,
        downloadDir,
        defaultDownloadDir
    });

    socket.on('refresh-interfaces', () => {
        socket.emit('network-interfaces', {
            interfaces: getAllIps(),
            currentIp: IP,
            port: PORT
        });
    });

    socket.on('browse-download-dir', () => {
        if (process.platform !== 'win32') {
            socket.emit('browse-download-dir-result', {
                ok: false,
                error: '当前系统不支持弹出系统目录选择框，请直接手动输入路径'
            });
            return;
        }
        const escapedInitial = downloadDir.replace(/'/g, "''");
        const psScript = `
Add-Type -AssemblyName System.Windows.Forms
$form = New-Object System.Windows.Forms.Form
$form.TopMost = $true
$dialog = New-Object System.Windows.Forms.FolderBrowserDialog
$dialog.Description = '请选择音乐保存目录'
$dialog.SelectedPath = '${escapedInitial}'
$dialog.ShowNewFolderButton = $true
$result = $dialog.ShowDialog($form)
$form.Dispose()
if ($result -eq [System.Windows.Forms.DialogResult]::OK) {
    Write-Output $dialog.SelectedPath
}
`;
        execFile('powershell.exe', ['-NoProfile', '-STA', '-Command', psScript], {timeout: 120000}, (err, stdout) => {
            if (err) {
                socket.emit('browse-download-dir-result', {
                    ok: false,
                    error: err.message
                });
                return;
            }
            const chosen = stdout.trim();
            if (!chosen) {
                socket.emit('browse-download-dir-result', {ok: true, canceled: true});
                return;
            }
            socket.emit('browse-download-dir-result', {ok: true, path: chosen});
        });
    });

    socket.on('save-settings', (payload: { selectedIp?: string; downloadDir?: string }) => {
        try {
            const ips = getAllIps();
            const nextIp = payload?.selectedIp?.trim() || IP;
            const ipFound = ips.find(item => item.address === nextIp);
            if (!ipFound) {
                socket.emit('settings-saved', {ok: false, error: `未找到网卡 IP: ${nextIp}`});
                return;
            }

            const rawDir = payload?.downloadDir?.trim();
            const nextDir = rawDir ? path.resolve(rawDir) : defaultDownloadDir;

            downloader.setDownloadDir(nextDir);
            downloadDir = downloader.getDownloadDir();

            let ssdpOk = true;
            let ssdpError: string | undefined;
            if (nextIp !== IP) {
                IP = nextIp;
                console.log(`[Server] Switching active interface to: ${ipFound.name} (${IP})`);
                const res = startSsdpServer(IP);
                ssdpOk = res.ok;
                ssdpError = res.error;
            }

            saveSettingsToDisk({
                selectedIp: IP,
                downloadDir
            });

            io.emit('network-interfaces', {
                interfaces: ips,
                currentIp: IP,
                port: PORT
            });
            io.emit('settings', {
                selectedIp: IP,
                downloadDir,
                defaultDownloadDir
            });
            socket.emit('settings-saved', {
                ok: true,
                ip: IP,
                downloadDir,
                ssdpOk,
                error: ssdpError
            });
        } catch (err: any) {
            socket.emit('settings-saved', {
                ok: false,
                error: err?.message || '保存设置失败'
            });
        }
    });

    socket.on('select-interface', (selectedIp: string) => {
        const ips = getAllIps();
        const found = ips.find(item => item.address === selectedIp);
        if (!found) {
            socket.emit('interface-switched', {ok: false, ip: IP, error: `未找到网卡 IP: ${selectedIp}`});
            return;
        }
        IP = selectedIp;
        console.log(`[Server] Switching active interface to: ${found.name} (${IP})`);
        const result = startSsdpServer(IP);
        saveSettingsToDisk({selectedIp: IP, downloadDir});
        io.emit('network-interfaces', {
            interfaces: ips,
            currentIp: IP,
            port: PORT
        });
        socket.emit('interface-switched', {ok: result.ok, ip: IP, error: result.error});
    });

    socket.on('clear-queue', () => {
        downloader.clearQueue();
    });

    socket.on('play-progress', (progress: { currentTime?: number; duration?: number }) => {
        if (progress) {
            const oldTime = playerProgress.currentTime;
            playerProgress.currentTime = progress.currentTime || 0;
            playerProgress.duration = progress.duration || 0;

            // If time change is significant, seek happened in browser. Broadcast notification!
            if (Math.abs(playerProgress.currentTime - oldTime) > 3) {
                notifySubscribers();
            }
        }
    });

    socket.on('player-state-change', (state: string) => {
        if (currentMedia.state !== state) {
            currentMedia.state = state;
            console.log(`[Web Player Sync] Web player changed state to: ${state}`);
            io.emit('media-state', currentMedia);
            notifySubscribers();
        }
    });

    socket.on('player-media-change', (data: { uri: string; title: string }) => {
        if (data) {
            currentMedia.uri = data.uri;
            currentMedia.title = data.title;
            io.emit('media-state', currentMedia);
            console.log(`[Web Player Sync] Web player changed media to: ${data.title} (${data.uri})`);
            notifySubscribers();
        }
    });

    socket.on('player-ended', () => {
        if (nextMedia.uri) {
            console.log(`[Web Player Sync] Song ended. Auto switching to next preloaded song: ${nextMedia.title}`);
            currentMedia.uri = nextMedia.uri;
            currentMedia.title = nextMedia.title;
            currentMedia.metadata = nextMedia.metadata;
            currentMedia.state = 'PLAYING';
            playerProgress.currentTime = 0;
            playerProgress.duration = 0;

            nextMedia.uri = '';
            nextMedia.title = '';
            nextMedia.metadata = '';

            io.emit('play-now', {
                url: currentMedia.uri,
                title: currentMedia.title,
                auto: true
            });

            io.emit('media-state', currentMedia);
            notifySubscribers();
        } else {
            playerProgress.currentTime = playerProgress.duration;
            currentMedia.state = 'STOPPED';
            console.log(`[Web Player Sync] Song ended (${currentMedia.title}). State -> STOPPED, pos=${formatSecondsToTime(playerProgress.currentTime)}/${formatSecondsToTime(playerProgress.duration)}, subs=${subscriptions.size}`);
            io.emit('media-state', currentMedia);
            notifySubscribers();
        }
    });

    socket.on('pause-task', (id) => {
        downloader.pauseTask(id);
    });

    socket.on('resume-task', (id) => {
        downloader.resumeTask(id);
    });

    socket.on('remove-task', (id) => {
        downloader.removeTask(id);
    });

    socket.on('disconnect', () => {
        console.log('[Socket] Client disconnected');
    });
});

// Start HTTP Server
server.listen(PORT, '0.0.0.0', () => {
    console.log(`[HTTP Server] DLNA Service is running on http://${IP}:${PORT}/description.xml`);
    console.log(`[HTTP Server] Test Frontend is running on http://${IP}:${PORT}`);

    startSsdpServer(IP);

    process.on('SIGINT', () => {
        console.log('\n[Server] Shutting down SSDP and HTTP servers...');
        if (ssdpServer) {
            try {
                ssdpServer.stop();
            } catch {}
        }
        server.close(() => {
            console.log('[Server] Server stopped. Goodbye!');
            process.exit(0);
        });
    });
});
