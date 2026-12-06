// Starts each animated diagram when it comes on the screen, and stops it when it goes off.
// The button of a diagram pauses it and starts it again.
const figures = document.querySelectorAll<HTMLElement>('.bf-anim');

const seen = new IntersectionObserver(
	(entries) => {
		for (const e of entries) e.target.classList.toggle('is-on', e.isIntersecting);
	},
	{ threshold: 0.35 },
);

for (const fig of figures) {
	if (fig.dataset.bfReady) continue;
	fig.dataset.bfReady = '1';
	seen.observe(fig);
	const button = fig.querySelector<HTMLButtonElement>('.bf-anim-toggle');
	button?.addEventListener('click', () => {
		const paused = fig.toggleAttribute('data-paused');
		button.textContent = paused ? 'Play' : 'Pause';
	});
}
