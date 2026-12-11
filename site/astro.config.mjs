// @ts-check
import { defineConfig } from 'astro/config';
import starlight from '@astrojs/starlight';

export default defineConfig({
	site: 'https://boxfork.dev',
	integrations: [
		starlight({
			title: 'boxfork',
			description: 'The open-source AI sandbox for agents: CPU and GPU sandboxes that you can snapshot and fork, on your own machine.',
			logo: { light: './src/assets/mark-light.svg', dark: './src/assets/mark-dark.svg', alt: '' },
			social: [{ icon: 'github', label: 'GitHub', href: 'https://github.com/mvplab-ai/boxfork' }],
			customCss: [
				'@fontsource/archivo-black/400.css',
				'@fontsource-variable/inter',
				'@fontsource-variable/jetbrains-mono',
				'./src/styles/boxfork.css',
				'./src/styles/anim.css',
			],
			expressiveCode: {
				themes: ['github-dark-default', 'github-light-default'],
				styleOverrides: { borderRadius: '4px', frames: { frameBoxShadowCssValue: 'none' }, codeFontFamily: "'JetBrains Mono Variable', ui-monospace, monospace" },
			},
			head: [
				{ tag: 'meta', attrs: { property: 'og:image', content: 'https://boxfork.dev/og.jpg' } },
				// The animated diagrams wait until they are on the screen only when JavaScript runs.
				{ tag: 'script', content: "document.documentElement.classList.add('bf-js')" },
			],
			sidebar: [
				{
					label: 'Learn',
					items: [
						{ label: 'Quickstart in 5 minutes', link: '/start/quickstart/' },
						{ label: 'How it works', link: '/start/how-it-works/' },
						{
							label: 'Concepts',
							items: [
								{ label: 'Sandbox', link: '/concepts/sandbox/' },
								{ label: 'Snapshot and fork', link: '/concepts/snapshot-and-fork/' },
								{ label: 'Reset', link: '/concepts/reset/' },
								{ label: 'Warm pool', link: '/concepts/pools/' },
								{ label: 'Suspend and wake', link: '/concepts/suspend/' },
								{ label: 'Volumes', link: '/concepts/volumes/' },
								{ label: 'GPUs', link: '/concepts/gpu/' },
								{ label: 'Clusters', link: '/concepts/clusters/' },
							],
						},
						{ label: 'Tutorial', link: '/tutorial/' },
					],
				},
				{
					label: 'Guides',
					items: [
						{ label: 'Use with any LLM', link: '/use/llm/' },
						{ label: 'RL with boxfork', link: '/use/rl/' },
						{ label: 'User guide', link: '/guide/' },
						{ label: 'Self-hosting', link: '/self-hosting/' },
						{ label: 'Deploy: choose a setup', link: '/deploy/' },
						{ label: 'Install on a Linux machine', link: '/install/' },
						{ label: 'AWS', link: '/aws/' },
						{ label: 'Google Cloud', link: '/gcp/' },
						{ label: 'Kubernetes with k3s', link: '/k3s/' },
						{ label: 'Many hosts behind one address', link: '/clusters/' },
						{ label: 'Troubleshooting', link: '/troubleshooting/' },
					],
				},
				{
					label: 'Reference',
					items: [
						{ autogenerate: { directory: 'reference' } },
						{ label: 'Security model', link: '/security/' },
						{ label: 'Performance', link: '/performance/' },
						{ label: 'Roadmap', link: '/roadmap/' },
					],
				},
				{
					label: 'Contribute',
					collapsed: true,
					items: [
						{ label: 'Architecture', link: '/architecture/' },
						{ label: 'Design decisions', link: '/decisions/' },
						{ label: 'Development', link: '/development/' },
						{ label: 'Tests', link: '/testing/' },
						{ label: 'Releasing', link: '/releasing/' },
						{ label: 'Writing style', link: '/style/' },
						{ label: 'Internals', collapsed: true, items: [{ autogenerate: { directory: 'internals' } }] },
					],
				},
			],
		}),
	],
});
