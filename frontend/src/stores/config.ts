import {computed, reactive, toRefs} from 'vue'
import {acceptHMRUpdate, defineStore} from 'pinia'

import {getApiBaseUrl, getApiRootUrl, InvalidApiUrlProvidedError} from '@/helpers/apiUrl'
import {canonicalApiBaseUrl} from '@/client/requestContext'
import {info, type VikunjaInfos, type AuthInfo, type LegalLink} from '@/client/generated'
import {publicClient} from '@/client/publicClient'
import {ApiError} from '@/client/problem'
import {captureClientRequestContext, isClientRequestContextCurrent} from '@/client/requestContext'

import type {IProvider} from '@/types/IProvider'
import type {ILinkAttachmentProvider} from '@/types/ILinkAttachmentProvider'
import type {ProFeature} from '@/constants/proFeatures'

// Modified by mia·nube on 2026-11-03: on the v2.7.1 merge the state follows the
// generated VikunjaInfos wire type. `commit` (2026-08-08: the source revision
// this instance was built from, reported by /info, used by the About view's
// AGPL-3.0 §13 source offer; empty means no offer) comes through it unchanged;
// `link_attachment_providers` (2026-08-03: the external systems a task
// attachment may reference instead of storing, server-configured so no
// deployment detail is carried in the bundle) is narrowed to providers whose
// picker URL is navigable.
export type ConfigState = Required<Omit<VikunjaInfos,
	'$schema' | 'auth' | 'legal' | 'available_migrators' | 'enabled_background_providers' | 'enabled_pro_features' | 'link_attachment_providers'
>> & {
	available_migrators: string[]
	enabled_background_providers: string[]
	enabled_pro_features: string[]
	link_attachment_providers: ILinkAttachmentProvider[]
	legal: {
		links: Required<LegalLink>[],
	}
	auth: {
		local: Required<NonNullable<AuthInfo['local']>>
		ldap: Required<NonNullable<AuthInfo['ldap']>>
		openid_connect: {
			enabled: boolean,
			providers: IProvider[],
		}
	}
}

// These reach window.location.href (redirectToProvider) and :href, where a javascript: value
// would run on our own origin.
const NAVIGABLE_URL_SCHEMES = [
	'http:',
	'https:',
]

export function navigableUrl(url: string | undefined): string {
	if (!url) {
		return ''
	}
	try {
		return NAVIGABLE_URL_SCHEMES.includes(new URL(url, window.location.origin).protocol) ? url : ''
	} catch {
		return ''
	}
}

function legalLinks(legal: VikunjaInfos['legal']): ConfigState['legal']['links'] {
	// APIs from before legal.links only send the deprecated urls.
	const links = legal?.links ?? [
		{
			text: 'Imprint',
			url: legal?.imprint_url,
		},
		{
			text: 'Privacy Policy',
			url: legal?.privacy_policy_url,
		},
	]
	return links
		.map(link => ({
			text: link.text ?? '',
			url: navigableUrl(link.url),
		}))
		.filter(link => link.text !== '' && link.url !== '')
}

function defaultConfig(): ConfigState {
	return {
		version: '',
		commit: '',
		email_reminders_enabled: true,
		frontend_url: '',
		motd: '',
		link_sharing_enabled: true,
		max_file_size: '20MB',
		max_items_per_page: 50,
		available_migrators: [],
		task_attachments_enabled: true,
		totp_enabled: true,
		enabled_background_providers: [],
		legal: {
			links: [],
		},
		caldav_enabled: false,
		user_deletion_enabled: true,
		task_comments_enabled: true,
		demo_mode_enabled: false,
		webhooks_enabled: false,
		auth: {
			local: {
				enabled: true,
				registration_enabled: true,
			},
			ldap: {
				enabled: false,
			},
			openid_connect: {
				enabled: false,
				providers: [],
			},
		},
		public_teams_enabled: false,
		allow_icon_changes: true,
		enabled_pro_features: [],
		concurrent_writes: false,
		link_attachment_providers: [],
	}
}

export const useConfigStore = defineStore('config', () => {
	const state: ConfigState = reactive(defaultConfig())

	const migratorsEnabled = computed(() => state.available_migrators?.length > 0)
	const apiBase = computed(() => new URL(`${getApiRootUrl()}/`, window.location.origin).href.replace(/\/$/, ''))

	function setConfig(config: VikunjaInfos) {
		const {$schema: _schema, ...wire} = config
		Reflect.deleteProperty(wire, '__proto__')
		const defaults = defaultConfig()

		Object.assign(state, wire, {
			available_migrators: config.available_migrators ?? [],
			enabled_background_providers: config.enabled_background_providers ?? [],
			enabled_pro_features: config.enabled_pro_features ?? [],
			// The picker URL becomes an iframe src and the only origin the picker
			// accepts messages from, so a provider without a navigable one is dropped
			// rather than embedded.
			link_attachment_providers: (config.link_attachment_providers ?? [])
				.map(provider => ({
					key: provider.key ?? '',
					name: provider.name ?? '',
					picker_url: navigableUrl(provider.picker_url),
				}))
				.filter(provider => provider.key !== '' && provider.picker_url !== ''),
			legal: {
				links: legalLinks(config.legal),
			},
			auth: {
				local: {...defaults.auth.local, ...config.auth?.local},
				ldap: {...defaults.auth.ldap, ...config.auth?.ldap},
				openid_connect: {
					enabled: config.auth?.openid_connect?.enabled ?? false,
					providers: (config.auth?.openid_connect?.providers ?? []).map(provider => ({
						...provider,
						name: provider.name ?? '',
						key: provider.key ?? '',
						auth_url: navigableUrl(provider.auth_url),
						client_id: provider.client_id ?? '',
						logout_url: navigableUrl(provider.logout_url),
						scope: provider.scope ?? 'openid email profile',
					})),
				},
			},
		})
	}

	function isProFeatureEnabled(name: ProFeature): boolean {
		return state.enabled_pro_features?.includes(name) ?? false
	}

	async function update(): Promise<boolean> {
		const request = captureClientRequestContext()
		let config: VikunjaInfos
		try {
			const response = await info({
				client: publicClient,
				baseUrl: canonicalApiBaseUrl(getApiBaseUrl()),
			})
			config = response.data
		} catch (e) {
			throw e instanceof Error && !(e instanceof ApiError) ? e : new InvalidApiUrlProvidedError()
		}

		if (typeof config.version === 'undefined') {
			throw new InvalidApiUrlProvidedError()
		}

		// A newer probe already owns window.API_URL; writing this answer would stomp it.
		if (!isClientRequestContextCurrent(request)) {
			return false
		}

		setConfig(config)
		return !!config
	}

	return {
		...toRefs(state),

		migratorsEnabled,
		apiBase,
		setConfig,
		isProFeatureEnabled,
		update,
	}

})

// support hot reloading
if (import.meta.hot) {
	import.meta.hot.accept(acceptHMRUpdate(useConfigStore, import.meta.hot))
}
