import type { paths } from './hf-openapi';

type JsonOf<R> = R extends { content: { 'application/json': infer J } } ? J : never;
type GetOk<P extends keyof paths> = paths[P] extends { get: { responses: { 200: infer R } } }
	? JsonOf<R>
	: never;
// Fields hfd may omit even though the HF spec requires them.
type Sparse<T, K extends keyof T> = Omit<T, K> & Partial<Pick<T, K>>;

// Derived from the checked-in HF OpenAPI subset (pnpm gen:api).
type TreeEntrySpec = GetOk<'/api/models/{namespace}/{repo}/tree/{rev}/{path}'>[number];
// downloaded: hub extension, bytes a pull mirror fetched so far of LFS content not yet in Xet storage.
export type TreeEntry = TreeEntrySpec & { path: string; downloaded?: number };
export type RepoRefs = GetOk<'/api/models/{namespace}/{repo}/refs'>;
export type RefEntry = RepoRefs['branches'][number];
type CommitSpec = GetOk<'/api/models/{namespace}/{repo}/commits/{rev}'>[number];
export type Commit = Sparse<CommitSpec, 'authors' | 'title'>;
export type QuickSearch = Partial<GetOk<'/api/quicksearch'>>;
export type TagsByType = GetOk<'/api/models-tags-by-type'>;
export type TagEntry = NonNullable<TagsByType[keyof TagsByType]>[number];
type UserOverviewSpec = GetOk<'/api/users/{username}/overview'>;
export type UserOverview = Sparse<UserOverviewSpec, Exclude<keyof UserOverviewSpec, 'user'>>;
type WhoAmISpec = GetOk<'/api/whoami-v2'>;
export type WhoAmI = Sparse<WhoAmISpec, Exclude<keyof WhoAmISpec, 'name'>>;

export interface Page<T> {
	items: T[];
	next: string | null;
	total: number | null;
}

// The spec does not describe the list/info endpoints; every field a hub may omit is optional.
export interface RepoSummary {
	id: string;
	_id?: string;
	author?: string;
	sha?: string;
	private?: boolean;
	gated?: boolean | 'auto' | 'manual';
	disabled?: boolean;
	lastModified?: string;
	createdAt?: string;
	likes?: number;
	downloads?: number;
	trendingScore?: number;
	tags?: string[];
	pipeline_tag?: string;
	library_name?: string;
	description?: string;
	cardData?: Record<string, unknown>;
	sdk?: string;
	emoji?: string;
	title?: string;
	runtime?: SpaceRuntime;
}

// The local runner reports hardware "local" and the repositories it mounted for the app.
export interface SpaceRuntime {
	stage?: string;
	hardware?: { current?: string | null; requested?: string | null };
	errorMessage?: string;
	sha?: string;
	host?: string;
	subdomain?: string;
	mounts?: { type: 'models' | 'datasets'; id: string; revision: string }[];
	/** The weights of the Space's models against this computer's memory; blocked when it was not started for that. */
	memory?: {
		model: string;
		modelBytes: number;
		totalBytes: number;
		memoryBytes: number;
		blocked: boolean;
	};
	/** What the runner found missing on this computer. */
	warnings?: string[];
}

export interface Sibling {
	rfilename: string;
	size?: number;
	blobId?: string;
	lfs?: { oid: string; size: number; pointerSize?: number };
}

export interface RepoInfo extends RepoSummary {
	modelId?: string;
	siblings?: Sibling[];
	config?: Record<string, unknown>;
	safetensors?: { total?: number; parameters?: Record<string, number> };
	usedStorage?: number;
	widgetData?: unknown[];
	spaces?: string[];
	paperswithcode_id?: string | null;
	citation?: string;
	transformersInfo?: Record<string, unknown>;
	// Spaces: public app origin plus the models and datasets the app declares.
	host?: string;
	subdomain?: string;
	models?: string[];
	datasets?: string[];
}

// Hub-managed download queue (/api/hub/downloads).
export type DownloadState = 'queued' | 'running' | 'paused' | 'waiting' | 'done' | 'failed';

export interface DownloadJob {
	id: string;
	repo: string; // storage name: owner/name, datasets/owner/name, spaces/owner/name
	commit: string;
	path: string;
	oid: string;
	size: number;
	downloaded: number;
	state: DownloadState;
	error?: string;
	addedAt: string;
	finishedAt?: string;
}

export interface EngineDownload {
	oid: string;
	downloaded: number;
	repo?: string;
	path?: string;
	size?: number;
}

export interface DownloadsView {
	concurrency: number;
	jobs: DownloadJob[];
	engine: EngineDownload[];
}

export interface ByteCount {
	count: number;
	bytes: number;
}

// Storage footprint of a repository (/api/{type}s/{id}/storage, /api/hub/storage).
export interface RepoStorage {
	type: 'model' | 'dataset' | 'space';
	id: string;
	mirror: boolean;
	git: number;
	lfs: ByteCount;
	stored: ByteCount;
	exclusive: number;
}

export interface OrgStorage {
	name: string;
	repos: number;
	git: number;
	lfs: ByteCount;
	stored: ByteCount;
	exclusive: number;
}

export interface StorageReport {
	generatedAt: string;
	orgs: OrgStorage[];
	repos: RepoStorage[];
}

// hfd's /internal/usage.
export interface HubUsage {
	Repository: {
		Objects: { Count: number; Bytes: number };
		Other: { Count: number; Bytes: number };
	};
	Xet: Record<string, { Count?: number; Bytes?: number } | number>;
	Spool: { Count: number; Bytes: number };
	Mirror: { Count: number; Bytes: number };
}

// hfd's /internal/gc step.
export interface GcStep {
	dry_run: boolean;
	done: boolean;
	prune?: {
		repositories: number;
		deleted_git_objects: number;
		deleted_git_bytes: number;
		reclaimed_bytes: number;
		live_objects: number;
		unlinked: string[];
		skipped_in_grace: number;
	};
	storage?: {
		swept_shards: number;
		swept_xorbs: number;
		reclaimed_bytes: number;
		skipped_in_grace: number;
		dangling: string[];
		done: boolean;
	};
	spools?: { SweptSpools?: number; ReclaimedBytes?: number } & Record<string, unknown>;
	mirror?: Record<string, unknown>;
	errors?: string[];
}
