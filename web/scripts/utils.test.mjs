import assert from 'node:assert/strict';
import test from 'node:test';
import {
	findContainingRootFolder,
	normalizeCustomFormatDraft,
	parseBackendBool,
	parsePositiveSafeIntegerId,
	rebasePathForRoot,
	resolveDirectReleaseHref,
	safeExternalHref
} from '../src/lib/utils.ts';

test('parseBackendBool matches backend fieldIndex.boolVal semantics', () => {
	assert.equal(parseBackendBool(true), true);
	assert.equal(parseBackendBool(false), false);
	assert.equal(parseBackendBool(null, false), false);
	assert.equal(parseBackendBool(undefined, true), true);
	assert.equal(parseBackendBool('false'), false);
	assert.equal(parseBackendBool('FALSE'), false);
	assert.equal(parseBackendBool('False'), false);
	assert.equal(parseBackendBool('0'), false);
	assert.equal(parseBackendBool('f'), false);
	assert.equal(parseBackendBool('F'), false);
	assert.equal(parseBackendBool(' true '), true);
	assert.equal(parseBackendBool('TRUE'), true);
	assert.equal(parseBackendBool('True'), true);
	assert.equal(parseBackendBool('1'), true);
	assert.equal(parseBackendBool('t'), true);
	assert.equal(parseBackendBool('T'), true);
	assert.equal(parseBackendBool(0), false);
	assert.equal(parseBackendBool(1), true);
	assert.equal(parseBackendBool(2), true);

	assert.throws(() => parseBackendBool('yes'));
	assert.throws(() => parseBackendBool('no'));
	assert.throws(() => parseBackendBool(''));
	assert.throws(() => parseBackendBool({}));
	assert.throws(() => parseBackendBool([]));
	assert.throws(() => parseBackendBool(Number.NaN));
});

test('normalizeCustomFormatDraft normalizes checkbox strings and rejects invalid booleans', () => {
	const schemas = [
		{
			id: 0,
			implementation: 'LanguageSpecification',
			implementationName: 'Language',
			negate: false,
			required: false,
			fields: [
				{ name: 'value', type: 'select', advanced: false, privacy: 'normal', isFloat: false },
				{ name: 'exceptLanguage', type: 'checkbox', advanced: false, privacy: 'normal', isFloat: false }
			]
		}
	];

	const normalized = normalizeCustomFormatDraft(
		{
			id: 1,
			name: 'Not English',
			includeCustomFormatWhenRenaming: false,
			specifications: [
				{
					id: 0,
					name: 'English',
					implementation: 'LanguageSpecification',
					implementationName: 'Language',
					negate: false,
					required: false,
					fields: [
						{ name: 'value', type: 'select', value: 1 },
						{ name: 'exceptLanguage', type: 'checkbox', value: 'false' }
					]
				}
			]
		},
		schemas
	);

	assert.equal(normalized.specifications[0].fields[1].value, false);

	const normalizedTrue = normalizeCustomFormatDraft(
		{
			id: 2,
			name: 'Except English',
			includeCustomFormatWhenRenaming: false,
			specifications: [
				{
					id: 0,
					name: 'English',
					implementation: 'LanguageSpecification',
					implementationName: 'Language',
					negate: false,
					required: false,
					fields: [
						{ name: 'value', value: 1 },
						{ name: 'exceptLanguage', value: true }
					]
				}
			]
		},
		schemas
	);
	assert.equal(normalizedTrue.specifications[0].fields[1].value, true);
	assert.equal(normalizedTrue.specifications[0].fields[1].type, 'checkbox');

	assert.throws(
		() =>
			normalizeCustomFormatDraft(
				{
					id: 3,
					name: 'Bad Bool',
					includeCustomFormatWhenRenaming: false,
					specifications: [
						{
							id: 0,
							name: 'English',
							implementation: 'LanguageSpecification',
							implementationName: 'Language',
							negate: false,
							required: false,
							fields: [{ name: 'exceptLanguage', type: 'checkbox', value: 'maybe' }]
						}
					]
				},
				schemas
			),
		/exceptLanguage/
	);
});

test('normalizeCustomFormatDraft uses schema type as authority over conflicting field.type', () => {
	const schemas = [
		{
			id: 0,
			implementation: 'LanguageSpecification',
			implementationName: 'Language',
			negate: false,
			required: false,
			fields: [
				{ name: 'value', type: 'select', advanced: false, privacy: 'normal', isFloat: false },
				{ name: 'exceptLanguage', type: 'checkbox', advanced: false, privacy: 'normal', isFloat: false }
			]
		},
		{
			id: 0,
			implementation: 'ReleaseTitleSpecification',
			implementationName: 'Release Title',
			negate: false,
			required: false,
			fields: [
				{ name: 'value', type: 'textbox', advanced: false, privacy: 'normal', isFloat: false }
			]
		}
	];

	// Schema says checkbox, submitted JSON says text -> coerce boolean and fix field.type for rendering
	const checkboxLabeledText = normalizeCustomFormatDraft(
		{
			id: 10,
			name: 'Schema Checkbox',
			includeCustomFormatWhenRenaming: false,
			specifications: [
				{
					id: 0,
					name: 'English',
					implementation: 'LanguageSpecification',
					implementationName: 'Language',
					negate: false,
					required: false,
					fields: [
						{ name: 'value', type: 'select', value: 1 },
						{ name: 'exceptLanguage', type: 'text', value: 'false' }
					]
				}
			]
		},
		schemas
	);
	assert.equal(checkboxLabeledText.specifications[0].fields[1].value, false);
	assert.equal(checkboxLabeledText.specifications[0].fields[1].type, 'checkbox');

	// Schema says textbox, submitted JSON says checkbox -> keep text pattern and restore schema type
	const textLabeledCheckbox = normalizeCustomFormatDraft(
		{
			id: 11,
			name: 'Schema Text',
			includeCustomFormatWhenRenaming: false,
			specifications: [
				{
					id: 0,
					name: 'Remux',
					implementation: 'ReleaseTitleSpecification',
					implementationName: 'Release Title',
					negate: false,
					required: false,
					fields: [{ name: 'value', type: 'checkbox', value: '(?i)\\bremux\\b' }]
				}
			]
		},
		schemas
	);
	assert.equal(textLabeledCheckbox.specifications[0].fields[0].value, '(?i)\\bremux\\b');
	assert.equal(textLabeledCheckbox.specifications[0].fields[0].type, 'textbox');

	// Unknown field without a schema still falls back to submitted field.type
	const unknownCheckbox = normalizeCustomFormatDraft(
		{
			id: 12,
			name: 'Unknown Spec',
			includeCustomFormatWhenRenaming: false,
			specifications: [
				{
					id: 0,
					name: 'Custom',
					implementation: 'CustomUnknownSpecification',
					implementationName: 'Custom',
					negate: false,
					required: false,
					fields: [{ name: 'flag', type: 'checkbox', value: 'true' }]
				}
			]
		},
		schemas
	);
	assert.equal(unknownCheckbox.specifications[0].fields[0].value, true);
	assert.equal(unknownCheckbox.specifications[0].fields[0].type, 'checkbox');
});

test('normalizeCustomFormatDraft rejects non-array spec.fields and defaults omitted fields', () => {
	const baseSpec = {
		id: 0,
		name: 'Release Title',
		implementation: 'ReleaseTitleSpecification',
		implementationName: 'Release Title',
		negate: false,
		required: false
	};

	const withOmittedFields = normalizeCustomFormatDraft({
		id: 1,
		name: 'No Fields',
		includeCustomFormatWhenRenaming: false,
		specifications: [{ ...baseSpec }]
	});
	assert.deepEqual(withOmittedFields.specifications[0].fields, []);

	for (const badFields of [{ value: 'x265' }, 'not-an-array', null, 42]) {
		assert.throws(
			() =>
				normalizeCustomFormatDraft({
					id: 2,
					name: 'Bad Fields',
					includeCustomFormatWhenRenaming: false,
					specifications: [{ ...baseSpec, fields: badFields }]
				}),
			/Specification "fields" must be an array/
		);
	}
});

test('normalizeCustomFormatDraft restores schema selectOptions and clears stale options on non-select fields', () => {
	const languageOptions = [
		{ value: 1, name: 'English', order: 0, dividerAfter: false },
		{ value: 2, name: 'French', order: 1, dividerAfter: false }
	];
	const schemas = [
		{
			id: 0,
			implementation: 'LanguageSpecification',
			implementationName: 'Language',
			negate: false,
			required: false,
			fields: [
				{
					name: 'value',
					type: 'select',
					advanced: false,
					privacy: 'normal',
					isFloat: false,
					selectOptions: languageOptions
				},
				{ name: 'exceptLanguage', type: 'checkbox', advanced: false, privacy: 'normal', isFloat: false }
			]
		},
		{
			id: 0,
			implementation: 'ReleaseTitleSpecification',
			implementationName: 'Release Title',
			negate: false,
			required: false,
			fields: [
				{ name: 'value', type: 'textbox', advanced: false, privacy: 'normal', isFloat: false }
			]
		}
	];

	// Minimal pasted language field gets both type and selectOptions from schema
	const minimalLang = normalizeCustomFormatDraft(
		{
			id: 20,
			name: 'English Only',
			includeCustomFormatWhenRenaming: false,
			specifications: [
				{
					id: 0,
					name: 'English',
					implementation: 'LanguageSpecification',
					implementationName: 'Language',
					negate: false,
					required: false,
					fields: [{ name: 'value', value: 1 }]
				}
			]
		},
		schemas
	);
	assert.equal(minimalLang.specifications[0].fields[0].type, 'select');
	assert.deepEqual(minimalLang.specifications[0].fields[0].selectOptions, languageOptions);
	assert.notEqual(minimalLang.specifications[0].fields[0].selectOptions, languageOptions);

	// Known textbox with conflicting submitted selectOptions has stale options cleared
	const textboxWithOptions = normalizeCustomFormatDraft(
		{
			id: 21,
			name: 'Remux Title',
			includeCustomFormatWhenRenaming: false,
			specifications: [
				{
					id: 0,
					name: 'Remux',
					implementation: 'ReleaseTitleSpecification',
					implementationName: 'Release Title',
					negate: false,
					required: false,
					fields: [
						{
							name: 'value',
							type: 'select',
							value: 'REMUX',
							selectOptions: [{ value: 1, name: 'Stale', order: 0, dividerAfter: false }]
						}
					]
				}
			]
		},
		schemas
	);
	assert.equal(textboxWithOptions.specifications[0].fields[0].type, 'textbox');
	assert.equal(textboxWithOptions.specifications[0].fields[0].selectOptions, undefined);
	assert.equal('selectOptions' in textboxWithOptions.specifications[0].fields[0], false);
});

test('normalizeCustomFormatDraft rejects overflowing JSON checkbox numbers (1e400)', () => {
	const schemas = [
		{
			id: 0,
			implementation: 'LanguageSpecification',
			implementationName: 'Language',
			negate: false,
			required: false,
			fields: [
				{ name: 'exceptLanguage', type: 'checkbox', advanced: false, privacy: 'normal', isFloat: false }
			]
		}
	];

	const parsed = JSON.parse(
		JSON.stringify({
			id: 30,
			name: 'Overflow Checkbox',
			includeCustomFormatWhenRenaming: false,
			specifications: [
				{
					id: 0,
					name: 'English',
					implementation: 'LanguageSpecification',
					implementationName: 'Language',
					negate: false,
					required: false,
					fields: [{ name: 'exceptLanguage', value: '__OVERFLOW__' }]
				}
			]
		}).replace('"__OVERFLOW__"', '1e400')
	);

	assert.equal(parsed.specifications[0].fields[0].value, Number.POSITIVE_INFINITY);
	assert.throws(() => normalizeCustomFormatDraft(parsed, schemas), /exceptLanguage.*Infinity/);
});

test('normalizeCustomFormatDraft restores the canonical implementation with or without fields', () => {
	const schemas = [
		{
			id: 0,
			implementation: 'LanguageSpecification',
			implementationName: 'Language',
			negate: false,
			required: false,
			fields: [
				{ name: 'exceptLanguage', type: 'checkbox', advanced: false, privacy: 'normal', isFloat: false }
			]
		}
	];

	const normalized = normalizeCustomFormatDraft(
		{
			id: 40,
			name: 'Trimmed Lookup',
			includeCustomFormatWhenRenaming: false,
			specifications: [
				{
					id: 0,
					name: 'English',
					implementation: '  languageSPECIFICATION  ',
					implementationName: 'Language',
					negate: false,
					required: false,
					fields: [{ name: ' exceptLanguage ', value: 'false' }]
				},
				{ implementation: 'languagespecification' }
			]
		},
		schemas
	);

	assert.equal(normalized.specifications[0].implementation, 'LanguageSpecification');
	assert.equal(normalized.specifications[0].fields[0].type, 'checkbox');
	assert.equal(normalized.specifications[0].fields[0].value, false);
	assert.deepEqual(normalized.specifications[1], {
		implementation: 'LanguageSpecification',
		fields: []
	});
});

test('normalizeCustomFormatDraft copies schema isFloat precision for numeric fields', () => {
	const schemas = [
		{
			id: 0,
			implementation: 'SizeSpecification',
			implementationName: 'Size',
			negate: false,
			required: false,
			fields: [
				{ name: 'min', type: 'number', advanced: false, privacy: 'normal', isFloat: true },
				{ name: 'max', type: 'number', advanced: false, privacy: 'normal', isFloat: true }
			]
		},
		{
			id: 0,
			implementation: 'YearSpecification',
			implementationName: 'Year',
			negate: false,
			required: false,
			fields: [
				{ name: 'min', type: 'number', advanced: false, privacy: 'normal', isFloat: false },
				{ name: 'max', type: 'number', advanced: false, privacy: 'normal', isFloat: false }
			]
		}
	];

	const normalized = normalizeCustomFormatDraft(
		{
			id: 50,
			name: 'Fractional Size',
			includeCustomFormatWhenRenaming: false,
			specifications: [
				{
					id: 0,
					name: 'Size',
					implementation: 'SizeSpecification',
					implementationName: 'Size',
					negate: false,
					required: false,
					fields: [
						{ name: 'min', value: 1.5 },
						{ name: 'max', value: 12.75 }
					]
				},
				{
					id: 0,
					name: 'Year',
					implementation: 'YearSpecification',
					implementationName: 'Year',
					negate: false,
					required: false,
					fields: [{ name: 'min', value: 2020, isFloat: true }]
				}
			]
		},
		schemas
	);

	assert.equal(normalized.specifications[0].fields[0].type, 'number');
	assert.equal(normalized.specifications[0].fields[0].isFloat, true);
	assert.equal(normalized.specifications[0].fields[0].value, 1.5);
	assert.equal(normalized.specifications[0].fields[1].type, 'number');
	assert.equal(normalized.specifications[0].fields[1].isFloat, true);
	assert.equal(normalized.specifications[0].fields[1].value, 12.75);

	assert.equal(normalized.specifications[1].fields[0].type, 'number');
	assert.equal(normalized.specifications[1].fields[0].isFloat, false);
});

test('rebasePathForRoot preserves nested relative paths, boundaries, and separators', () => {
	assert.equal(rebasePathForRoot('/tv/anime/Show', '/tv', '/archive'), '/archive/anime/Show');
	assert.equal(rebasePathForRoot('/tv/anime/Show/', '/tv/', '/archive/'), '/archive/anime/Show');
	assert.equal(rebasePathForRoot('/tv/Show', '/tv', '/archive'), '/archive/Show');
	// Preserve trailing whitespace in POSIX series directory names
	assert.equal(rebasePathForRoot('/tv/Show ', '/tv', '/archive'), '/archive/Show ');
	assert.equal(rebasePathForRoot('/tv/anime/Show ', '/tv', '/archive'), '/archive/anime/Show ');
	assert.equal(rebasePathForRoot('/tv/Show /', '/tv/', '/archive/'), '/archive/Show ');
	assert.equal(rebasePathForRoot('/other/Show ', '/tv', '/archive'), '/archive/Show ');
	// Root boundary check: /tv must not prefix-match /tv-hd
	assert.equal(rebasePathForRoot('/tv-hd/Show', '/tv', '/archive'), '/archive/Show');
	// Same root (even with trailing slash) leaves path unchanged
	assert.equal(rebasePathForRoot('/tv/anime/Show', '/tv', '/tv/'), '/tv/anime/Show');
	// POSIX comparison remains case-sensitive
	assert.equal(rebasePathForRoot('/tv/anime/Show', '/tv', '/TV'), '/TV/anime/Show');
	// Filesystem root
	assert.equal(rebasePathForRoot('/anime/Show', '/', '/archive'), '/archive/anime/Show');
	assert.equal(rebasePathForRoot('/tv/anime/Show', '/tv', '/'), '/anime/Show');
	// POSIX literal backslashes in series directory names must be preserved
	assert.equal(rebasePathForRoot('/tv/A\\B', '/tv', '/archive'), '/archive/A\\B');
	assert.equal(rebasePathForRoot('/tv/anime/A\\B/', '/tv/', '/archive/'), '/archive/anime/A\\B');
	assert.equal(rebasePathForRoot('/tv/A\\B\\', '/tv', '/archive'), '/archive/A\\B\\');
	// Windows drive-letter paths (including mixed casing and nested folders)
	assert.equal(
		rebasePathForRoot('C:\\tv\\anime\\Show', 'C:\\tv\\', 'D:\\archive\\'),
		'D:\\archive\\anime\\Show'
	);
	assert.equal(
		rebasePathForRoot('c:\\TV\\anime\\Show', 'C:\\tv', 'D:\\archive'),
		'D:\\archive\\anime\\Show'
	);
	assert.equal(
		rebasePathForRoot('c:\\TV\\Anime\\My Show\\', 'C:\\tv\\', 'D:\\Archive\\'),
		'D:\\Archive\\Anime\\My Show'
	);
	assert.equal(
		rebasePathForRoot('c:\\TV\\anime\\Show', 'C:\\tv', 'c:\\TV\\'),
		'c:\\TV\\anime\\Show'
	);
	assert.equal(
		rebasePathForRoot('C:\\tv-hd\\Show', 'C:\\tv', 'D:\\archive'),
		'D:\\archive\\Show'
	);
	assert.equal(
		rebasePathForRoot('C:\\tv\\anime\\Show', 'C:\\tv', 'D:\\'),
		'D:\\anime\\Show'
	);
	assert.equal(
		rebasePathForRoot('c:/TV/anime/Show', 'C:\\tv\\', 'D:/archive/'),
		'D:/archive/anime/Show'
	);
	// Windows UNC paths (case-insensitive matching, original relative spelling preserved)
	assert.equal(
		rebasePathForRoot('\\\\SERVER\\TV\\anime\\Show', '\\\\server\\tv', '\\\\server\\archive'),
		'\\\\server\\archive\\anime\\Show'
	);
	assert.equal(
		rebasePathForRoot('\\\\SERVER\\TV\\anime\\Show', '\\\\server\\tv\\', '\\\\SERVER\\TV'),
		'\\\\SERVER\\TV\\anime\\Show'
	);
});

test('findContainingRootFolder picks the deepest matching root across POSIX and Windows paths', () => {
	assert.equal(
		findContainingRootFolder('/tv/anime/Show', ['/tv', '/tv/anime', '/archive']),
		'/tv/anime'
	);
	assert.equal(findContainingRootFolder('/tv/Show ', ['/tv', '/archive']), '/tv');
	assert.equal(findContainingRootFolder('/tv/ ', ['/tv', '/archive']), '/tv');
	assert.equal(
		findContainingRootFolder('/tv-hd/Show', ['/tv', '/archive']),
		undefined
	);
	assert.equal(
		findContainingRootFolder('c:\\TV\\anime\\Show', ['C:\\tv\\', 'D:\\archive']),
		'C:\\tv\\'
	);
	assert.equal(
		findContainingRootFolder('\\\\SERVER\\TV\\anime\\Show', ['\\\\server\\tv']),
		'\\\\server\\tv'
	);
});

test('findContainingRootFolder and rebasePathForRoot recognize slash-spelled UNC paths', () => {
	const target = '//SERVER/TV/anime/Show';
	const recordedRoot = '\\\\server\\tv';
	assert.equal(
		findContainingRootFolder(target, [recordedRoot, '//server/tv/anime']),
		'//server/tv/anime'
	);
	assert.equal(findContainingRootFolder(target, [recordedRoot]), recordedRoot);
	assert.equal(rebasePathForRoot(target, recordedRoot, '/archive'), '/archive/anime/Show');
	assert.equal(
		rebasePathForRoot(target, recordedRoot, '//server/archive'),
		'//server/archive/anime/Show'
	);
});

test('safeExternalHref and resolveDirectReleaseHref enforce allowlist and fallback order', () => {
	assert.equal(
		safeExternalHref('magnet:?xt=urn:btih:0123456789abcdef'),
		'magnet:?xt=urn:btih:0123456789abcdef'
	);
	assert.equal(
		safeExternalHref('https://downloads.example/release.torrent'),
		'https://downloads.example/release.torrent'
	);
	assert.equal(safeExternalHref('javascript:alert(1)'), null);
	assert.equal(safeExternalHref('data:text/html,<script>alert(1)</script>'), null);
	assert.equal(safeExternalHref('not a valid url'), null);

	// When both URLs are allowed, prefer the magnet URL
	assert.equal(
		resolveDirectReleaseHref(
			'magnet:?xt=urn:btih:0123456789abcdef',
			'https://downloads.example/release.torrent'
		),
		'magnet:?xt=urn:btih:0123456789abcdef'
	);
	// Disallowed/malformed magnet falls back to valid HTTPS download URL
	assert.equal(
		resolveDirectReleaseHref('javascript:alert(1)', 'https://downloads.example/fallback.torrent'),
		'https://downloads.example/fallback.torrent'
	);
	assert.equal(
		resolveDirectReleaseHref('not-a-magnet', 'https://downloads.example/fallback.torrent'),
		'https://downloads.example/fallback.torrent'
	);
	// Both rejected returns null
	assert.equal(
		resolveDirectReleaseHref('javascript:alert(1)', 'data:text/plain,evil'),
		null
	);
});

test('parsePositiveSafeIntegerId accepts only exact positive safe integer strings', () => {
	assert.equal(parsePositiveSafeIntegerId('1'), 1);
	assert.equal(parsePositiveSafeIntegerId('123'), 123);
	assert.equal(parsePositiveSafeIntegerId('9007199254740991'), Number.MAX_SAFE_INTEGER);

	// Unsafe integers (including values that round to an even unsafe integer or lose precision)
	assert.equal(parsePositiveSafeIntegerId('9007199254740992'), null);
	assert.equal(parsePositiveSafeIntegerId('9007199254740993'), null);

	// Fractional, zero, negative, whitespace, leading-zero, and non-numeric inputs
	assert.equal(parsePositiveSafeIntegerId('1.5'), null);
	assert.equal(parsePositiveSafeIntegerId('0'), null);
	assert.equal(parsePositiveSafeIntegerId('-1'), null);
	assert.equal(parsePositiveSafeIntegerId(' 1 '), null);
	assert.equal(parsePositiveSafeIntegerId('01'), null);
	assert.equal(parsePositiveSafeIntegerId('Infinity'), null);
	assert.equal(parsePositiveSafeIntegerId('1e3'), null);
	assert.equal(parsePositiveSafeIntegerId(''), null);
	assert.equal(parsePositiveSafeIntegerId(undefined), null);
	assert.equal(parsePositiveSafeIntegerId(null), null);
});
