export namespace dlna {
	
	export class MediaState {
	    uri: string;
	    title: string;
	    state: string;
	    metadata?: string;
	
	    static createFrom(source: any = {}) {
	        return new MediaState(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.uri = source["uri"];
	        this.title = source["title"];
	        this.state = source["state"];
	        this.metadata = source["metadata"];
	    }
	}
	export class NetInterface {
	    name: string;
	    address: string;
	
	    static createFrom(source: any = {}) {
	        return new NetInterface(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.name = source["name"];
	        this.address = source["address"];
	    }
	}

}

export namespace downloader {
	
	export class DownloadTask {
	    id: string;
	    url: string;
	    filename: string;
	    creator?: string;
	    status: string;
	    progress: number;
	    totalBytes: number;
	    downloadedBytes: number;
	    error?: string;
	    addedAt: string;
	
	    static createFrom(source: any = {}) {
	        return new DownloadTask(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.id = source["id"];
	        this.url = source["url"];
	        this.filename = source["filename"];
	        this.creator = source["creator"];
	        this.status = source["status"];
	        this.progress = source["progress"];
	        this.totalBytes = source["totalBytes"];
	        this.downloadedBytes = source["downloadedBytes"];
	        this.error = source["error"];
	        this.addedAt = source["addedAt"];
	    }
	}

}

export namespace main {
	
	export class BrowseDirResult {
	    ok: boolean;
	    path?: string;
	    canceled?: boolean;
	    error?: string;
	
	    static createFrom(source: any = {}) {
	        return new BrowseDirResult(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.ok = source["ok"];
	        this.path = source["path"];
	        this.canceled = source["canceled"];
	        this.error = source["error"];
	    }
	}
	export class InitialState {
	    tasks: downloader.DownloadTask[];
	    mediaState: dlna.MediaState;
	    interfaces: dlna.NetInterface[];
	    currentIp: string;
	    port: number;
	    downloadDir: string;
	    defaultDownloadDir: string;
	
	    static createFrom(source: any = {}) {
	        return new InitialState(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.tasks = this.convertValues(source["tasks"], downloader.DownloadTask);
	        this.mediaState = this.convertValues(source["mediaState"], dlna.MediaState);
	        this.interfaces = this.convertValues(source["interfaces"], dlna.NetInterface);
	        this.currentIp = source["currentIp"];
	        this.port = source["port"];
	        this.downloadDir = source["downloadDir"];
	        this.defaultDownloadDir = source["defaultDownloadDir"];
	    }
	
		convertValues(a: any, classs: any, asMap: boolean = false): any {
		    if (!a) {
		        return a;
		    }
		    if (a.slice && a.map) {
		        return (a as any[]).map(elem => this.convertValues(elem, classs));
		    } else if ("object" === typeof a) {
		        if (asMap) {
		            for (const key of Object.keys(a)) {
		                a[key] = new classs(a[key]);
		            }
		            return a;
		        }
		        return new classs(a);
		    }
		    return a;
		}
	}
	export class SaveSettingsResult {
	    ok: boolean;
	    ip: string;
	    downloadDir: string;
	    ssdpOk: boolean;
	    error?: string;
	
	    static createFrom(source: any = {}) {
	        return new SaveSettingsResult(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.ok = source["ok"];
	        this.ip = source["ip"];
	        this.downloadDir = source["downloadDir"];
	        this.ssdpOk = source["ssdpOk"];
	        this.error = source["error"];
	    }
	}

}

