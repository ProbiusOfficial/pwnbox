export namespace main {
	
	export class AdvancedSettingsView {
	    qemuDir: string;
	    qemuBios: string;
	    proxyBind: string;
	    daemonAddr: string;
	    effectiveQemu: string;
	    effectiveBios: string;
	    effectiveProxy: string;
	    effectiveDaemon: string;
	    dataDir: string;
	    installDir: string;
	    settingsPath: string;
	
	    static createFrom(source: any = {}) {
	        return new AdvancedSettingsView(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.qemuDir = source["qemuDir"];
	        this.qemuBios = source["qemuBios"];
	        this.proxyBind = source["proxyBind"];
	        this.daemonAddr = source["daemonAddr"];
	        this.effectiveQemu = source["effectiveQemu"];
	        this.effectiveBios = source["effectiveBios"];
	        this.effectiveProxy = source["effectiveProxy"];
	        this.effectiveDaemon = source["effectiveDaemon"];
	        this.dataDir = source["dataDir"];
	        this.installDir = source["installDir"];
	        this.settingsPath = source["settingsPath"];
	    }
	}
	export class ComponentStatus {
	    id: string;
	    version: string;
	    installed: string;
	    size: number;
	    state: string;
	    detail: string;
	    tier: number;
	    required: boolean;
	
	    static createFrom(source: any = {}) {
	        return new ComponentStatus(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.id = source["id"];
	        this.version = source["version"];
	        this.installed = source["installed"];
	        this.size = source["size"];
	        this.state = source["state"];
	        this.detail = source["detail"];
	        this.tier = source["tier"];
	        this.required = source["required"];
	    }
	}
	export class EnvStatus {
	    runtime_ok: boolean;
	    runtime_path: string;
	    qemu_ok: boolean;
	    qemu_path: string;
	    assets_ok: boolean;
	    assets_note: string;
	    image_ok: boolean;
	    image_tag: string;
	    data_dir: string;
	    install_dir: string;
	    payload_ok: boolean;
	    payload_dir: string;
	    bundle_image: string;
	    ready: boolean;
	
	    static createFrom(source: any = {}) {
	        return new EnvStatus(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.runtime_ok = source["runtime_ok"];
	        this.runtime_path = source["runtime_path"];
	        this.qemu_ok = source["qemu_ok"];
	        this.qemu_path = source["qemu_path"];
	        this.assets_ok = source["assets_ok"];
	        this.assets_note = source["assets_note"];
	        this.image_ok = source["image_ok"];
	        this.image_tag = source["image_tag"];
	        this.data_dir = source["data_dir"];
	        this.install_dir = source["install_dir"];
	        this.payload_ok = source["payload_ok"];
	        this.payload_dir = source["payload_dir"];
	        this.bundle_image = source["bundle_image"];
	        this.ready = source["ready"];
	    }
	}
	export class ExecResult {
	    stdout: string;
	    stderr: string;
	    exitCode: number;
	
	    static createFrom(source: any = {}) {
	        return new ExecResult(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.stdout = source["stdout"];
	        this.stderr = source["stderr"];
	        this.exitCode = source["exitCode"];
	    }
	}
	export class FileEntry {
	    name: string;
	    path: string;
	    kind: string;
	    size: number;
	
	    static createFrom(source: any = {}) {
	        return new FileEntry(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.name = source["name"];
	        this.path = source["path"];
	        this.kind = source["kind"];
	        this.size = source["size"];
	    }
	}
	export class ImageInfo {
	    name: string;
	    tag: string;
	    digest: string;
	    size: number;
	
	    static createFrom(source: any = {}) {
	        return new ImageInfo(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.name = source["name"];
	        this.tag = source["tag"];
	        this.digest = source["digest"];
	        this.size = source["size"];
	    }
	}
	export class UninstallCandidate {
	    path: string;
	    source: string;
	    verified: boolean;
	
	    static createFrom(source: any = {}) {
	        return new UninstallCandidate(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.path = source["path"];
	        this.source = source["source"];
	        this.verified = source["verified"];
	    }
	}
	export class UninstallPlan {
	    installDir: string;
	    dataDir: string;
	    source: string;
	    verified: boolean;
	    candidates: UninstallCandidate[];
	
	    static createFrom(source: any = {}) {
	        return new UninstallPlan(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.installDir = source["installDir"];
	        this.dataDir = source["dataDir"];
	        this.source = source["source"];
	        this.verified = source["verified"];
	        this.candidates = this.convertValues(source["candidates"], UninstallCandidate);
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
	export class UpdateStatus {
	    current: string;
	    latest: string;
	    hasUpdate: boolean;
	    published: string;
	    patchAsset: string;
	    downloadSize: number;
	    fullSize: number;
	    components: number;
	    note: string;
	    canAutoUpdate: boolean;
	
	    static createFrom(source: any = {}) {
	        return new UpdateStatus(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.current = source["current"];
	        this.latest = source["latest"];
	        this.hasUpdate = source["hasUpdate"];
	        this.published = source["published"];
	        this.patchAsset = source["patchAsset"];
	        this.downloadSize = source["downloadSize"];
	        this.fullSize = source["fullSize"];
	        this.components = source["components"];
	        this.note = source["note"];
	        this.canAutoUpdate = source["canAutoUpdate"];
	    }
	}
	export class diskUsage {
	    dataDir: string;
	    vmBytes: number;
	    imagesBytes: number;
	    kernelsBytes: number;
	    totalBytes: number;
	    diskFree: number;
	    diskTotal: number;
	    hostFree: number;
	    hostTotal: number;
	
	    static createFrom(source: any = {}) {
	        return new diskUsage(source);
	    }
	
	    constructor(source: any = {}) {
	        if ('string' === typeof source) source = JSON.parse(source);
	        this.dataDir = source["dataDir"];
	        this.vmBytes = source["vmBytes"];
	        this.imagesBytes = source["imagesBytes"];
	        this.kernelsBytes = source["kernelsBytes"];
	        this.totalBytes = source["totalBytes"];
	        this.diskFree = source["diskFree"];
	        this.diskTotal = source["diskTotal"];
	        this.hostFree = source["hostFree"];
	        this.hostTotal = source["hostTotal"];
	    }
	}

}

