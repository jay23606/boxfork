// @ts-check
import { defineConfig } from 'astro/config';
import starlight from '@astrojs/starlight';

export default defineConfig({
	site: 'https://boxfork.dev',
	integrations: [
		starlight({
			title: 'boxfork',
			description: 'The open-source AI sandbox for agents: CPU and GPU sandboxes that you can snapshot and fork, on your own machine.',
			social: [{ icon: 'github', label: 'GitHub', href: 'https://github.com/mvplab-ai/boxfork' }],
			customCss: ['./src/styles/boxfork.css'],
			head: [
				{ tag: 'meta', attrs: { property: 'og:image', content: 'https://boxfork.dev/og.jpg' } },
			],
			sidebar: [
				{ label: 'Start', items: ['tutorial', 'guide', 'install', 'aws', 'gcp', 'troubleshooting'] },
				{ label: 'Reference', items: [{ autogenerate: { directory: 'reference' } }] },
				{ label: 'Concepts', items: ['architecture', 'security', 'performance', 'decisions'] },
				{
					label: 'Contribute',
					items: ['development', 'testing', 'style', { label: 'Internals', collapsed: true, items: [{ autogenerate: { directory: 'internals' } }] }],
				},
			],
		}),
	],
});
