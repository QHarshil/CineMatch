/**
 * Deterministic check of an assistant pick's reason against the title's
 * catalog metadata.
 *
 * reasonContradictions reads the model-written reason for claims about the
 * title's release year or decade, runtime, media type, original language and
 * genres, and returns one short finding for each claim the metadata
 * contradicts. Reasons are short prose that also describe other titles, the
 * setting, the plot and what the title is not, so the checker prefers missing
 * a contradiction to raising a false alarm. It ignores claims inside negated,
 * comparative and setting phrases ("not a horror film", "fans of Oldboy
 * (2003)", "set in the 1980s"), and counts a genre, media or language word
 * only when a phrase such as "a tense thriller" or "this series" ties it to
 * this title. An empty result means no contradiction was found, not that the
 * reason is accurate.
 */

import type { Movie } from "../../frontend/src/types/movie.ts";

const wordSet = (list: string): ReadonlySet<string> => new Set(list.trim().split(/\s+/));

/** Replaces this title's name so its words are never read as claims. */
const TITLE_MARK = "\uE000";
const TOKEN_PATTERN = /\d{1,3}(?:,\d{3})+|\d+\.\d+|[\p{L}\p{N}]+(?:'\p{L}+)*|\S/gu;
const NAME_CHUNK = /[\p{L}\p{N}]+/gu;
const CAPITALISED = /^\p{Lu}/u;

type TokenKind = "word" | "number" | "title" | "punct";

interface Token {
  text: string;
  lower: string;
  kind: TokenKind;
  /** No whitespace separates it from the previous token. */
  glued: boolean;
  /** First word of a sentence, where a capital letter says nothing. */
  sentenceStart: boolean;
  /** Ends a clause: punctuation such as "," or a word such as "but". */
  boundary: boolean;
  /** Inside a negated, comparative or setting phrase. */
  muted: boolean;
}

interface Context {
  tokens: Token[];
  movie: Movie;
  /** Words of this title, which never count as claims. */
  titleWords: ReadonlySet<string>;
}

// Clause structure.
const CLAUSE_PUNCT = wordSet(". ! ? ; : , ) ] } |");
const SENTENCE_BREAKS = wordSet(". ! ? ; :");
const CLAUSE_WORDS = wordSet("but yet while whereas though although however instead it's");
const QUOTES = new Set(['"', "'", "*", "_"]);
/** After a muted phrase and a comma, these start an appositive about the same thing. */
const APPOSITIVE_STARTS = wordSet("which who whose a an the another itself also both");

/**
 * Words that open a phrase whose claims are not about this title: negation,
 * comparison with other titles, the person's request, and plot or setting.
 * The phrase runs to the end of the clause.
 */
const SCOPE_TRIGGERS: readonly string[][] = [
  // Negation and contrast.
  "not never no nor neither without lacks lacking lack unlike less fewer than minus sans absent",
  "avoids avoiding avoid skips skipping skip eschews eschewing forgoes forgoing ditches ditching trades",
  "trading swaps swapping except hardly barely scarcely beyond transcends transcending subverts",
  "subverting defies defying deconstructs parodies parody spoofs spoof satirizes satirises lampoons",
  "skewers mocks cannot nothing none vs versus",
  // Comparison, influence and other titles.
  "like similar akin reminiscent recalls recalling echoes echoing echo evokes evoking channels",
  "channeling channelling nods nod homage tribute vein compared comparison comparable liked loved",
  "enjoyed behind remake remakes remade reboot sequel prequel successor spinoff adapted adaptation",
  "adapts adapting inspired borrows borrowing riffs riff cousin companion pairs pair alongside shares",
  "sharing debt indebted influenced influence original earlier previous prior whose expands expanding",
  "continues revisits blend blends blending mix mixes mixing combines combining hybrid fuses fusing",
  "fusion marries meets part throwback nostalgia nostalgic recreates recreating pastiche callback",
  "callbacks",
  // The person's request.
  "if asked request requested want wants wanted craving your",
  // Plot and setting.
  "about set during follows following centers centres centered centred revolves focuses chronicles",
  "chronicling depicts depicting portrays portraying dramatizes dramatises dramatizing recounts",
  "recounting explores exploring examines examining traces tracing covers covering documents",
  "documenting tells telling",
]
  .flatMap((line) => line.split(" ").map((word) => [word]))
  .concat(
    [
      "instead of", "rather than", "far from", "anything but", "free of", "free from", "devoid of",
      "apart from", "aside from", "other than", "spirit of", "mold of", "mould of", "tradition of",
      "style of", "a la", "fans of", "fan of", "lovers of", "admirers of", "director of", "creator of",
      "creators of", "makers of", "maker of", "writer of", "team behind", "follow - up", "spin - off",
      "based on", "version of", "take on", "answer to", "shades of", "touch of", "touches of", "hint of",
      "hints of", "elements of", "element of", "dash of", "bit of", "tinge of", "notes of", "flavor of",
      "flavour of", "splash of", "sprinkle of", "streak of", "whiff of", "love letter", "looking for",
      "searching for", "mood for", "takes place", "taking place", "story of", "portrait of", "kind of",
      "sort of", "verges on", "borders on", "bordering on", "flirts with", "flirting with", "dabbles in",
      "veers into", "edges into", "drifts into", "dips into", "tips into", "leans into", "leaning into",
      "turns into",
    ].map((phrase) => phrase.split(" ")),
  )
  .sort((a, b) => b.length - a.length);

/** Hedges that qualify the clause before them, as in "a western in all but name". */
const HEDGES: readonly string[][] = [
  "in all but name", "at heart", "in spirit", "of sorts", "in disguise", "at its core", "at its heart",
  "in its bones", "at times", "in places", "in parts",
].map((phrase) => phrase.split(" "));

/** Trigger words that instead qualify a number, as in "less than 90 minutes" or "about 1942". */
const NUMERIC_TRIGGERS = wordSet("no not less fewer than about barely hardly");
const BOUND_FILLERS = wordSet("more less longer shorter than over under fewer even quite much just");

// Phrase structure.
const ALLOWED_DETERMINERS = wordSet("a an this");
const OTHER_DETERMINERS = wordSet(
  "the that these those its his her their my your our whose every each any some no another other most many all both one such what which",
);
const STOP_WORDS = wordSet(`
  of in on at by for with from to into onto about than as like over under after before through across
  between among against around without within via per upon toward towards i you he she it we they me
  him us them who whom there here is are was were be been being am has have had do does did will
  would can could should may might must shall makes make made gets get got feels feel felt seems seem
  becomes become became remains remain plays play turns turn keeps keep offers offer delivers deliver
  brings bring gives give love loves want wants watch need needs it's that's here's there's you'll
  you're they're he's she's if when where why how not also`);
/** Capitalised words that do not make a neighbouring claim word part of a name. */
const NEUTRAL = wordSet(`
  korean japanese french spanish italian german hindi chinese mandarin cantonese danish english
  american british sci fi scifi science fiction fantasy animated animation documentary docuseries
  horror comedy rom com romcom romance romantic western thriller crime musical mystery family action
  adventure drama history music kids reality soap talk news politics tv movie film series show season
  miniseries cinema anime south north i`);

/** Nouns a genre, media or language word can describe the title through. */
const GENRE_HEADS = wordSet(`
  film movie feature picture flick series show miniseries docuseries sitcom anime cartoon drama
  thriller comedy horror romance western musical documentary epic saga classic adventure fantasy
  mystery procedural caper noir satire melodrama tearjerker biopic anthology spectacle blockbuster
  chiller romp parable fable odyssey opera tale entry outing offering gem favorite favourite hit fare
  yarn`);
/** Nouns that show the word before them is a modifier of something else, as in "horror fans". */
const MODIFIED_NOUNS = wordSet(`
  elements element tropes trope fans fan lovers lover buffs buff aficionados devotees devotee junkies
  junkie nerds nerd geeks geek purists purist snobs snob crowd crowds audience audiences viewers writer
  writers author authors novel novels book books vibes vibe beats beat conventions convention
  influence influences edge undertones overtones flavor flavour touches touch streak sensibility
  sensibilities roots trappings leanings flourishes moments notes energy aesthetic aesthetics style
  feel tone staples staple icon icons legend legends master masters maestro director directors
  filmmaker filmmakers auteur auteurs veteran veterans king queen territory genre genres sequences
  sequence segment segments scenes scene set sets numbers number score scores soundtrack cues
  interludes talent background accompaniment subplot subplots thread threads angle twist twists bent
  slant lens mode register dna playbook chops credentials heritage history culture world footage
  approach realism techniques technique format look crew aspects aspect bits parts imagery atmosphere
  mood motifs motif iconography logic rules structure mechanics setup premise concept conceit hook
  framing frame backdrop setting gloss sheen veneer shell trimmings packaging skin garb costume
  costumes festival festivals noir school star stars theater theaters theatre theatres night nights
  maker makers industry critic critics canon franchise studies student students club clubs shoot
  stock grain reel reels camera cameras education career debut version versions adaptation
  adaptations remake remakes sequel prequel references reference quotes poster posters rights deal
  studio studios executive executives producer producers actor actors actress review reviews rating
  ratings trailer trailers premiere rental marathon marathons magic music length tie universe cut
  edition equivalent counterpart spinoff treatment forerunner predecessor original source regular
  regulars creator creators highlight entry installment peak bible host hosts runner runners business
  tunes stopper cast casting budget standards standard parody spoof pastiche homage riff
  deconstruction subversion commentary critique lore mythology creature creatures villain villains
  monster monsters jump between`);
/** Words that may follow a genre word used as a noun, as in "a western with" or "a musical that". */
const FUNCTION_FOLLOWERS = wordSet(`
  that which who whose with from by starring featuring set about where for and or but in on at is was
  are were that's you to it this of than as like if when into told made directed written shot filled
  packed steeped built anchored driven powered grounded rooted wrapped dressed framed laced soaked`);

// Release dates.
const RELEASE_WORDS = wordSet(`
  released release releasing premiered premiere premiering debuted debut debuting arrived arriving
  opened opening aired airing launched dropped bowed out made landed hit came appeared`);
const YEAR_SKIP_BEFORE = wordSet(`
  since until till til before after by circa c ca around about approximately roughly nearly almost
  early mid late between of through thru to pre post year summer winter spring autumn fall christmas
  halloween january february march april may june july august september october november december jan
  feb mar apr jun jul aug sep sept oct nov dec any`);
/** Words after a year that make it a count or date another work. */
const YEAR_SKIP_AFTER = wordSet(`
  minutes mins min hours hrs people votes reviews ratings episodes km miles feet ft meters metres
  dollars yen euros pounds copies screens theaters theatres pages words ad bc bce ce original version
  novel book play manga comic game games remake adaptation world season finale revival reboot sequel
  prequel predecessor`);
/** Events a year may date instead of the release, unless they modify a head noun ("a 2010 heist thriller"). */
const YEAR_EVENTS = wordSet(`
  war battle uprising massacre olympics election crisis disaster riots riot revolution coup attack
  attacks bombing bombings murders murder case killings killing earthquake tsunami pandemic recession
  crash shooting trial scandal invasion siege eruption flood famine heist robbery kidnapping abduction
  hijacking spill blackout strike protests protest standoff mission landing launch expedition flight
  voyage tour campaign summit championship cup final finals`);
/** A clause about awards, festivals or re-releases often gives a year other than the release. */
const YEAR_SKIP_CLAUSE = wordSet(`
  oscar oscars academy award awards palme cannes sundance venice berlinale tiff festival festivals
  emmy emmys globe globes bafta baftas winner won wins nominated nominee nomination nominations prize
  honors honours shortlisted restoration restored remaster remastered rerelease reissue anniversary
  4k cut extended edition revival reboot returned returns renewed cancelled canceled ended concluded
  wrapped finale`);
const YEAR_LINKS = wordSet(", ; and or & to - / through thru until till");
const CURRENCY = wordSet("$ # £ € ¥");
const DECADE_WORDS = new Map([
  ["twenties", 20], ["thirties", 30], ["forties", 40], ["fifties", 50], ["sixties", 60],
  ["seventies", 70], ["eighties", 80], ["nineties", 90], ["noughties", 0], ["aughts", 0],
]);
const DECADE_PARTS = wordSet("early mid late");
const DECADE_SKIP_BEFORE = wordSet(`
  since until till before after by through to between of pre post his her their my your our its any
  most other many all every into throughout across around circa`);
const DECADE_SKIP_AFTER = wordSet(`
  nostalgia nostalgic style styled aesthetic aesthetics vibe vibes throwback homage synth synths
  synthwave soundtrack music pop rock kids teens teen references setting culture fashion excess era
  decor look feel tone sensibility sensibilities americana suburbia revival influences influence sheen
  flavor flavour spirit mood atmosphere glow energy cool kitsch camp`);
const RATING_WORDS = wordSet("rated rating ratings score scores scored percent % metacritic rotten tomatoes tomatometer imdb");

// Runtime.
const MINUTE_WORDS = wordSet("minute minutes min mins");
const BOUND_PHRASES: ReadonlyArray<readonly [Bound, string[]]> = (
  [
    ["under", "under|just under|well under|barely under|a little under|comfortably under|less than|below|shorter than|fewer than|at most|no more than|no longer than|not more than|not over|not even|not quite"],
    ["over", "over|just over|well over|a little over|comfortably over|more than|longer than|at least|no less than|not under|upwards of|north of"],
  ] as const
)
  .flatMap(([bound, phrases]) => phrases.split("|").map((phrase) => [bound, phrase.split(" ")] as const))
  .sort((a, b) => b[1].length - a[1].length);
const BOUND_AFTER: ReadonlyArray<readonly [Bound, string[]]> = [
  ["under", ["or", "less"]], ["under", ["or", "under"]], ["under", ["or", "shorter"]], ["under", ["tops"]],
  ["under", ["max"]], ["under", ["maximum"]], ["over", ["or", "more"]], ["over", ["or", "longer"]],
];
const RUNTIME_ADJECTIVES = wordSet(`
  just only a an lean brisk tight taut trim compact breezy swift tidy mere scant bare short quick
  economical efficient slim svelte propulsive fleet nearly almost about around roughly approximately
  some barely nimble crisp punchy zippy sleek full whopping hefty sprawling epic generous leisurely
  patient unhurried long lengthy mammoth massive staggering solid satisfying tense gripping riveting
  brief`);
/** Words before "N minutes" that make it a stretch of the title, not its length. */
const ELAPSED_BEFORE = wordSet(`
  first last final opening closing initial after within few another extra additional remaining single
  several couple those these next past spare per between`);
const RUN_VERBS = wordSet("runs run running lasts last lasting clocks clocking goes");
const RUN_CUES = wordSet("runs run running runtime clocks length long lean brisk tight taut trim compact breezy packs packed tells wraps delivers crams");
const RUNTIME_SKIP_AFTER = wordSet(`
  in into later before after ago earlier of from until till left remaining more extra longer shorter
  sequence sequences scene scenes shot shots take takes oner opening prologue epilogue climax finale
  segment segments stretch chase battle fight monologue set setpiece intermission interval short shorts
  montage cameo single tracking break delay mark wait drive walk interview speech song number dance
  credits cut version edit extended recap preview trailer clip clips opener closer coda flashback
  pilot special overture bonus featurette`);
const PART_WORDS = wordSet(`
  scene scenes sequence sequences shot shots take oner opening prologue epilogue climax act acts
  segment segments stretch montage credits intermission cut version extended pilot special flashback
  finale premiere trailer`);
const EPISODE_WORDS = wordSet("episode episodes installment installments instalment instalments eps ep");
const RANGE_LINKS = wordSet("to and or - through");

// Media type.
const FILM_WORDS = wordSet("film movie");
const SERIES_WORDS = wordSet("series show miniseries docuseries");
const SERIES_PREFIXES = wordSet("mini docu tv");
const FILM_NOT_AFTER = wordSet("home student snuff stag");
const SHOW_NOT_AFTER = wordSet(`
  man woman one stage fashion magic horse puppet light freak side road slide peep trade award awards
  live floor art dog car air boat talent game quiz comedy music variety minstrel picture cooking talk
  reality news radio dance drag burlesque cabaret vaudeville circus trunk gallery solo sellout laser
  motor`);
const SHOW_VERB_FOLLOWERS = wordSet(`
  how that what why where when who whom us them him her me you off up its his their the a an our your
  signs no real genuine some remarkable great restraint range promise flashes glimpses sides both it
  this these those little much more enough any every each nothing everything something considerable
  admirable uncommon rare surprising true`);
const SEASON_WORDS = wordSet("season seasons");
// "four seasons" usually means the seasons of the year.
const SEASON_COUNTS = wordSet("one two three five six seven eight nine ten eleven twelve");
const ORDINALS = wordSet("first second third fourth fifth sixth seventh eighth ninth tenth final latest debut sophomore");

// Language.
const LANGUAGES = new Map<string, readonly string[]>([
  ["korean", ["ko"]], ["japanese", ["ja"]], ["french", ["fr"]], ["spanish", ["es"]],
  ["italian", ["it"]], ["german", ["de"]], ["hindi", ["hi"]], ["chinese", ["zh", "cn"]],
  ["mandarin", ["zh", "cn"]], ["cantonese", ["cn", "zh"]], ["danish", ["da"]],
]);
const LANGUAGE_HEADS = wordSet(`
  film movie feature picture flick series show miniseries drama thriller comedy horror romance western
  musical documentary docuseries epic saga classic cinema animation anime production melodrama noir
  sitcom procedural blockbuster hit gem language dialogue import title release`);

// Genres.
interface GenreRule {
  forms: readonly string[][];
  /** TMDB genres, movie or TV, that satisfy the claim. */
  genres: readonly string[];
  /** Names the title on its own, as in "a tense thriller". */
  head: boolean;
  /** As a noun it must be followed by a function word, since it is also an adjective ("a western town"). */
  adjective?: boolean;
  /** Nouns it can describe the title through; GENRE_HEADS when absent. */
  heads?: ReadonlySet<string>;
  /** Words right before it that change its meaning, as in "revenge fantasy" or "true crime". */
  notAfter?: ReadonlySet<string>;
  /** A capitalised word before it makes it part of a name, as in "Korean War". */
  notAfterName?: boolean;
  /** TMDB's TV genre list has no match, so a series cannot contradict it. */
  moviesOnly?: boolean;
}

const GENRE_RULES: readonly GenreRule[] = [
  { forms: [["sci", "-", "fi"], ["scifi"], ["science", "fiction"], ["science", "-", "fiction"]], genres: ["Science Fiction", "Sci-Fi & Fantasy"], head: true, adjective: true },
  {
    forms: [["fantasy"]], genres: ["Fantasy", "Sci-Fi & Fantasy"], head: true, adjective: true,
    notAfter: wordSet("revenge power wish fulfillment fulfilment male female adolescent teenage teen escapist childhood sexual erotic paranoid survival rescue boyhood girlhood suburban consumer capitalist colonial murder violent homicidal persecution delusional drug"),
  },
  { forms: [["animated"]], genres: ["Animation"], head: false },
  { forms: [["animation"]], genres: ["Animation"], head: true, adjective: true },
  { forms: [["documentary"], ["docuseries"], ["docu", "-", "series"]], genres: ["Documentary"], head: true },
  { forms: [["horror"]], genres: ["Horror"], head: true, adjective: true, moviesOnly: true },
  { forms: [["comedy"]], genres: ["Comedy"], head: true },
  { forms: [["rom", "-", "com"], ["romcom"]], genres: ["Romance", "Comedy"], head: true, moviesOnly: true },
  { forms: [["romance"]], genres: ["Romance"], head: false, heads: wordSet("film movie drama series miniseries feature flick classic epic"), moviesOnly: true },
  { forms: [["romantic"]], genres: ["Romance"], head: false, heads: wordSet("comedy drama film movie thriller fantasy epic musical feature classic flick series miniseries romp tearjerker melodrama"), moviesOnly: true },
  {
    forms: [["war"]], genres: ["War", "War & Politics"], head: false, notAfterName: true,
    heads: wordSet("film movie drama epic thriller picture series saga classic feature miniseries flick"),
    notAfter: wordSet("cold civil world trade drug gang turf price class culture star holy nuclear total proxy guerrilla bidding great gulf anti post pre drone format console flame mob family inner secret shadow information media gender race street territorial"),
  },
  { forms: [["western"]], genres: ["Western"], head: true, adjective: true },
  // TMDB tags crime, mystery and thriller titles inconsistently, so each accepts the others.
  { forms: [["thriller"]], genres: ["Thriller", "Crime", "Mystery"], head: true, moviesOnly: true },
  { forms: [["crime"]], genres: ["Crime", "Thriller", "Mystery"], head: false, notAfter: wordSet("true"), heads: wordSet("drama thriller film movie series show saga epic caper procedural classic comedy noir miniseries docuseries documentary flick picture mystery feature") },
  { forms: [["musical"]], genres: ["Music"], head: true, adjective: true, moviesOnly: true, heads: wordSet("comedy drama film movie fantasy romance biopic epic feature adventure series miniseries extravaganza classic") },
  { forms: [["mystery"]], genres: ["Mystery", "Crime", "Thriller"], head: false, heads: wordSet("thriller series show drama film movie miniseries comedy horror caper procedural saga feature flick") },
  { forms: [["family"]], genres: ["Family", "Kids"], head: false, heads: wordSet("film movie fare entertainment viewing watch favorite favourite classic feature flick") },
  { forms: [["action"]], genres: ["Action", "Action & Adventure"], head: false, notAfter: wordSet("live") },
  { forms: [["adventure"]], genres: ["Adventure", "Action & Adventure"], head: false },
];
const GENRE_FORMS = new Map<string, Array<{ rule: GenreRule; form: readonly string[] }>>();
for (const rule of GENRE_RULES) {
  for (const form of rule.forms) {
    const list = GENRE_FORMS.get(form[0]) ?? [];
    list.push({ rule, form });
    GENRE_FORMS.set(form[0], list);
  }
}
const CHAIN_WORDS = wordSet("and or cult");

type Bound = "about" | "under" | "over";

/**
 * Returns the claims in a pick's reason that contradict the title's catalog
 * metadata, as short findings such as "says 2003, released 2010". Skips any
 * check whose metadata is missing.
 */
export function reasonContradictions(reason: string, movie: Movie): string[] {
  if (!reason) return [];
  const title = normalize(movie.title ?? "");
  const tokens = tokenize(maskTitle(normalize(reason), title));
  muteScopes(tokens);
  const context: Context = { tokens, movie, titleWords: new Set((title.match(NAME_CHUNK) ?? []).map((w) => w.toLowerCase())) };
  const findings = [
    ...yearFindings(context),
    ...decadeFindings(context),
    ...runtimeFindings(context),
    ...mediaFindings(context),
    ...languageFindings(context),
    ...genreFindings(context),
  ];
  return [...new Set(findings)];
}

// Text preparation.

/** Folds Unicode variants of letters, spaces, quotes and dashes to plain ASCII punctuation. */
function normalize(text: string): string {
  return text
    .normalize("NFKD")
    .replace(/\p{M}+/gu, "")
    .normalize("NFC")
    .replace(/[\u200B-\u200D\u2060\uFEFF\u00AD]/g, "")
    .replace(/[\u2018\u2019\u201A\u201B\u2032\u02BC]/g, "'")
    .replace(/[\u201C\u201D\u201E\u201F\u2033\u00AB\u00BB\u2039\u203A]/g, '"')
    .replace(/[\u2010\u2011\u2212\uFE63]/g, "-")
    .replace(/\s*[\u2014\u2015\u2E3A\u2E3B]\s*/g, " ; ")
    .replace(/\s+[\u2012\u2013]\s+/g, " ; ")
    .replace(/[\u2012\u2013]/g, "-");
}

/**
 * Replaces each mention of this title, and of its name before a colon, with
 * TITLE_MARK. A one-word title must match case, so "Up" leaves "up" alone.
 */
function maskTitle(text: string, title: string): string {
  for (const name of new Set([title, title.split(/:|\s-\s/)[0]])) {
    const chunks = name.match(NAME_CHUNK);
    if (!chunks || chunks.join("").length < 2) continue;
    const flags = chunks.length > 1 ? "giu" : "gu";
    const pattern = new RegExp(`(?<![\\p{L}\\p{N}])${chunks.join("[^\\p{L}\\p{N}]{0,3}")}(?:'s)?(?![\\p{L}\\p{N}])`, flags);
    text = text.replace(pattern, ` ${TITLE_MARK} `);
  }
  return text;
}

function tokenize(text: string): Token[] {
  const tokens: Token[] = [];
  let lastEnd = -1;
  for (const match of text.matchAll(TOKEN_PATTERN)) {
    const raw = match[0];
    let kind: TokenKind = "punct";
    if (raw === TITLE_MARK) kind = "title";
    else if (/^\d[\d.,]*$/.test(raw)) kind = "number";
    else if (/^[\p{L}\p{N}]/u.test(raw)) kind = "word";
    tokens.push({ text: raw, lower: raw.toLowerCase(), kind, glued: match.index === lastEnd, sentenceStart: false, boundary: false, muted: false });
    lastEnd = match.index + raw.length;
  }
  let atSentenceStart = true;
  tokens.forEach((token, i) => {
    token.boundary = endsClause(tokens, i);
    if (token.kind === "punct") {
      if (SENTENCE_BREAKS.has(token.text) || (token.text === "-" && token.boundary)) atSentenceStart = true;
      return;
    }
    token.sentenceStart = atSentenceStart;
    atSentenceStart = false;
  });
  return tokens;
}

function endsClause(tokens: Token[], i: number): boolean {
  const token = tokens[i];
  if (token.kind === "punct") {
    if (CLAUSE_PUNCT.has(token.text)) return true;
    // A spaced hyphen separates clauses; a glued one joins a compound.
    return token.text === "-" && !(token.glued && tokens[i + 1]?.glued);
  }
  if (token.kind !== "word") return false;
  const next = tokens[i + 1]?.lower;
  if (token.lower === "instead" && next === "of") return false;
  if (token.lower === "it" && (next === "is" || next === "was")) return true;
  return CLAUSE_WORDS.has(token.lower);
}

/** Marks tokens inside negated, comparative and setting phrases. */
function muteScopes(tokens: Token[]): void {
  let muted = false;
  for (let i = 0; i < tokens.length; i++) {
    const length = muted ? 0 : triggerLength(tokens, i);
    if (length > 0) {
      for (let k = i; k < i + length; k++) tokens[k].muted = true;
      muted = true;
      i += length - 1;
      continue;
    }
    const token = tokens[i];
    if (token.boundary) {
      // "Like Oldboy, a 2003 thriller, ..." still describes Oldboy after the comma.
      muted = muted && (token.text === "," || token.text === ")") && APPOSITIVE_STARTS.has(nextWord(tokens, i));
      continue;
    }
    token.muted = muted;
  }
  for (let i = 0; i < tokens.length; i++) {
    const hedge = HEDGES.find((phrase) => phraseAt(tokens, i, phrase));
    if (!hedge) continue;
    for (let k = i - 1; k >= 0 && !tokens[k].boundary; k--) tokens[k].muted = true;
    i += hedge.length - 1;
  }
}

function triggerLength(tokens: Token[], i: number): number {
  const token = tokens[i];
  if (token.kind !== "word") return 0;
  for (const phrase of SCOPE_TRIGGERS) {
    if (phrase[0] !== token.lower || !phraseAt(tokens, i, phrase)) continue;
    if (phrase.length === 1 && isJoined(tokens, i)) continue;
    if (NUMERIC_TRIGGERS.has(token.lower) && leadsToNumber(tokens, i + phrase.length)) continue;
    return phrase.length;
  }
  if (token.lower.endsWith("n't") && !leadsToNumber(tokens, i + 1)) return 1;
  return 0;
}

function leadsToNumber(tokens: Token[], from: number): boolean {
  for (let k = from; k < from + 4 && k < tokens.length; k++) {
    const token = tokens[k];
    if (token.kind === "number" || /^\d+(?:mins?|minutes?)$/.test(token.lower)) return true;
    if (!BOUND_FILLERS.has(token.lower)) return false;
  }
  return false;
}

// Token helpers.

function phraseAt(tokens: Token[], i: number, phrase: readonly string[]): boolean {
  return phrase.every((part, k) => {
    const token = tokens[i + k];
    if (!token) return false;
    if (part === "-") return token.text === "-" && token.glued && tokens[i + k + 1]?.glued === true;
    return token.lower === part;
  });
}

function phraseEndsAt(tokens: Token[], end: number, phrase: readonly string[]): boolean {
  const start = end - phrase.length + 1;
  return start >= 0 && phraseAt(tokens, start, phrase) && tokens.slice(start, end + 1).every((t) => !t.boundary);
}

/** Joined to the previous token by a glued hyphen or slash, as in "neo-western". */
function joinedPrev(tokens: Token[], i: number): boolean {
  const link = tokens[i - 1];
  return !!link && tokens[i].glued && link.glued && (link.text === "-" || link.text === "/") && i >= 2;
}

/** Joined to the next token by a glued hyphen or slash, as in "film-noir". */
function joinedNext(tokens: Token[], i: number): boolean {
  const link = tokens[i + 1];
  return !!link && link.glued && (link.text === "-" || link.text === "/") && tokens[i + 2]?.glued === true;
}

function isJoined(tokens: Token[], i: number): boolean {
  return joinedPrev(tokens, i) || joinedNext(tokens, i);
}

/** The previous token's lowercase text when it is a word in the same clause. */
function wordBefore(tokens: Token[], i: number): string {
  const token = tokens[i - 1];
  return token && !token.boundary && token.kind === "word" ? token.lower : "";
}

function wordAfter(tokens: Token[], i: number): string {
  const token = tokens[i + 1];
  return token && !token.boundary && token.kind === "word" ? token.lower.replace(/'s$/, "") : "";
}

function nextWord(tokens: Token[], i: number): string {
  for (let k = i + 1; k < tokens.length; k++) {
    const token = tokens[k];
    if (token.kind === "punct" && (QUOTES.has(token.text) || token.text === "(")) continue;
    return token.kind === "punct" ? "" : token.lower;
  }
  return "";
}

function clauseHas(tokens: Token[], i: number, vocabulary: ReadonlySet<string>): boolean {
  const matches = (token: Token) => vocabulary.has(token.lower.replace(/'s$/, ""));
  for (let k = i; k >= 0 && !tokens[k].boundary; k--) if (matches(tokens[k])) return true;
  for (let k = i + 1; k < tokens.length && !tokens[k].boundary; k++) if (matches(tokens[k])) return true;
  return false;
}

/**
 * A capitalised word that is not a claim word. With `before`, the first word
 * of a sentence does not count, since its capital says nothing.
 */
function isName(token: Token | undefined, before: boolean): boolean {
  return !!token && token.kind === "word" && CAPITALISED.test(token.text) && !(before && token.sentenceStart) && !NEUTRAL.has(token.lower.replace(/'s$/, ""));
}

/** A capitalised claim word next to another name, as in "Mystery Train" or "Korean War". */
function inProperName(tokens: Token[], start: number, end: number): boolean {
  return CAPITALISED.test(tokens[start].text) && (isName(tokens[start - 1], true) || isName(tokens[end + 1], false));
}

/**
 * True when the claim word at `start` sits in a noun phrase opened by "a",
 * "an" or "this", or at the start of its clause, as in "a tense Korean
 * thriller" or "Drama and Thriller film from 2013". "The film" and "Bong's
 * film" may mean another title, so they do not count.
 */
function describesTitle(tokens: Token[], start: number): boolean {
  let modifiers = 0;
  for (let k = start - 1; k >= 0; k--) {
    const token = tokens[k];
    if (token.boundary) return true;
    if (token.kind === "punct") {
      if (token.text === "-" || token.text === "/" || token.text === "&" || token.text === "(" || QUOTES.has(token.text)) continue;
      return false;
    }
    if (token.kind === "title") return false;
    if (ALLOWED_DETERMINERS.has(token.lower)) return true;
    if (OTHER_DETERMINERS.has(token.lower) || STOP_WORDS.has(token.lower)) return false;
    if (token.lower.endsWith("'s") && !/^\d/.test(token.lower)) return false;
    if (++modifiers > 4) return false;
  }
  return true;
}

function modifiedNounFollows(tokens: Token[], i: number): boolean {
  return MODIFIED_NOUNS.has(wordAfter(tokens, i));
}

/** True when a head noun follows, possibly after other genre words, as in "sci-fi horror film". */
function modifiesHead(tokens: Token[], end: number, heads: ReadonlySet<string>): boolean {
  for (let k = end + 1, steps = 0; k < tokens.length && steps < 4; k++, steps++) {
    const token = tokens[k];
    if (token.boundary) return false;
    if (token.text === "&") continue;
    if (token.kind !== "word") return false;
    if (heads.has(token.lower.replace(/'s$/, "")) && !joinedNext(tokens, k)) return !modifiedNounFollows(tokens, k);
    if (CHAIN_WORDS.has(token.lower)) continue;
    const genre = genreFormAt(tokens, k);
    if (!genre) return false;
    k = genre.end;
  }
  return false;
}

function genreFormAt(tokens: Token[], i: number): { rule: GenreRule; end: number } | undefined {
  for (const { rule, form } of GENRE_FORMS.get(tokens[i]?.lower ?? "") ?? []) {
    if (phraseAt(tokens, i, form)) return { rule, end: i + form.length - 1 };
  }
  return undefined;
}

// Years and decades.

function yearFindings({ tokens, movie, titleWords }: Context): string[] {
  const released = movie.release_year;
  if (!(released > 0)) return [];
  const findings: string[] = [];
  tokens.forEach((token, i) => {
    const match = /^(\d{4})('s)?$/.exec(token.lower);
    if (!match || token.muted || titleWords.has(match[1])) return;
    const year = Number(match[1]);
    if (year < 1900 || year > 2099 || year === released) return;
    // "a 1990's thriller" names a decade; the decade check reads it.
    if (match[2] && year % 10 === 0) return;
    if (isYearClaim(tokens, i, movie)) findings.push(`says ${year}, released ${released}`);
  });
  return findings;
}

function isYearClaim(tokens: Token[], i: number, movie: Movie): boolean {
  const prev = tokens[i - 1];
  const next = tokens[i + 1];
  // "1984-style", "2008-2013", "12/2010", "$2000", "2010+".
  if (isJoined(tokens, i) || (prev && CURRENCY.has(prev.text)) || (next && (next.text === "%" || next.text === "+"))) return false;
  if (listedWithYear(tokens, i)) return false;
  const before = wordBefore(tokens, i);
  if (YEAR_SKIP_BEFORE.has(before)) return false;
  // "released in 2010" is a release year; "a family in 1942" is a setting.
  if (before === "in" && !releaseWordBefore(tokens, i - 1)) return false;
  const after = wordAfter(tokens, i);
  if (YEAR_SKIP_AFTER.has(after) || (YEAR_EVENTS.has(after) && !GENRE_HEADS.has(wordAfter(tokens, i + 1)))) return false;
  if (partOfOtherName(tokens, i) || inParenthesesAfterOtherName(tokens, i)) return false;
  if (clauseHas(tokens, i, YEAR_SKIP_CLAUSE)) return false;
  return !(movie.media_type === "tv" && (clauseHas(tokens, i, EPISODE_WORDS) || clauseHas(tokens, i, SEASON_WORDS)));
}

/** Part of a range or list of years, as in "between 1979 and 1986". */
function listedWithYear(tokens: Token[], i: number): boolean {
  return [-1, 1].some((step) => {
    const link = tokens[i + step];
    const other = tokens[i + 2 * step];
    return !!link && !!other && YEAR_LINKS.has(link.lower) && /^\d{4}/.test(other.text);
  });
}

function releaseWordBefore(tokens: Token[], i: number): boolean {
  for (let k = i - 1; k >= 0 && k >= i - 3 && !tokens[k].boundary; k--) {
    if (RELEASE_WORDS.has(tokens[k].lower)) return true;
  }
  return false;
}

/**
 * The year belongs to another name: "Blade Runner 2049", "the 2003 Oldboy",
 * "2001: A Space Odyssey", "Kubrick's 2001 is". "Nolan's 2014 epic" still
 * describes this title.
 */
function partOfOtherName(tokens: Token[], i: number): boolean {
  const prev = tokens[i - 1];
  // A possessive is a name even at the start of a sentence.
  if (prev?.lower.endsWith("'s") && isName(prev, false)) {
    const next = tokens[i + 1];
    const describesNoun = next?.kind === "word" && /^\p{Ll}/u.test(next.text) && !STOP_WORDS.has(next.lower);
    if (!describesNoun) return true;
  } else if (isName(prev, true)) {
    return true;
  }
  if (isName(tokens[i + 1], false)) return true;
  return tokens[i + 1]?.text === ":" && CAPITALISED.test(tokens[i + 2]?.text ?? "");
}

/** "Fans of Oldboy (2003)" or "(Oldboy, 2003)": the year dates another title. */
function inParenthesesAfterOtherName(tokens: Token[], i: number): boolean {
  let open = -1;
  for (let k = i - 1; k >= 0 && k >= i - 6; k--) {
    const text = tokens[k].text;
    if (text === "(") {
      open = k;
      break;
    }
    if (text === ")" || text === "." || text === "!" || text === "?") return false;
  }
  if (open < 0) return false;
  for (let k = open + 1; k < tokens.length && k <= open + 8 && tokens[k].text !== ")"; k++) {
    if (k !== i && isName(tokens[k], false)) return true;
  }
  let k = open - 1;
  while (k >= 0 && QUOTES.has(tokens[k].text)) k--;
  const named = tokens[k];
  return !!named && named.kind === "word" && /[\p{Lu}\p{N}]/u.test(named.text);
}

function decadeFindings({ tokens, movie, titleWords }: Context): string[] {
  const released = movie.release_year;
  if (!(released > 0)) return [];
  const findings: string[] = [];
  tokens.forEach((token, i) => {
    if (token.kind !== "word" || token.muted || titleWords.has(token.lower)) return;
    const digits = /^(\d{2}|\d{4})'?s$/.exec(token.lower);
    let starts: number[];
    let label: string;
    if (digits) {
      const value = Number(digits[1]);
      if (value % 10 !== 0) return;
      if (digits[1].length === 4) {
        if (value < 1900 || value > 2090) return;
        starts = [value];
      } else {
        starts = [1900 + value, 2000 + value];
      }
      label = `the ${digits[1]}s`;
    } else {
      const value = DECADE_WORDS.get(token.lower);
      if (value === undefined || wordBefore(tokens, i) !== "the") return;
      starts = value === 0 ? [2000] : [1900 + value, 2000 + value];
      label = `the ${token.lower}`;
    }
    if (starts.some((start) => released >= start && released <= start + 9)) return;
    if (isDecadeClaim(tokens, i)) findings.push(`says ${label}, released ${released}`);
  });
  return findings;
}

function isDecadeClaim(tokens: Token[], i: number): boolean {
  // "80s-style", "1980s-set".
  if (joinedNext(tokens, i)) return false;
  const start = tokens[i - 1]?.text === "'" && tokens[i].glued ? i - 1 : i;
  let k = start - 1;
  if (joinedPrev(tokens, start)) {
    if (!DECADE_PARTS.has(tokens[start - 2]?.lower ?? "")) return false;
    k = start - 3;
  } else if (DECADE_PARTS.has(tokens[k]?.lower ?? "")) {
    k--;
  }
  if (tokens[k]?.lower === "the") k--;
  const governing = tokens[k] && !tokens[k].boundary ? tokens[k].lower : "";
  // "set in the 80s", "in his 80s", "most 80s horror".
  if (DECADE_SKIP_BEFORE.has(governing)) return false;
  if (governing === "in" && !releaseWordBefore(tokens, k)) return false;
  // "1990's Goodfellas" dates another title.
  if (isName(tokens[i + 1], false)) return false;
  // "80s nostalgia", "80s horror vibe".
  let next = i;
  for (let genre = genreFormAt(tokens, next + 1); genre && next - i < 4; genre = genreFormAt(tokens, next + 1)) next = genre.end;
  const after = wordAfter(tokens, next);
  if (DECADE_SKIP_AFTER.has(after) || MODIFIED_NOUNS.has(after)) return false;
  return !clauseHas(tokens, i, RATING_WORDS);
}

// Runtime.

function runtimeFindings({ tokens, movie }: Context): string[] {
  const runtime = movie.runtime;
  if (!(runtime > 0)) return [];
  const findings: string[] = [];
  tokens.forEach((token, i) => {
    const claim = readMinutes(tokens, i);
    if (!claim || token.muted) return;
    const before = boundBefore(tokens, i);
    let bound = claim.plus ? "over" : before.bound;
    bound = boundAfter(tokens, claim.end) ?? bound;
    if (!isRuntimeClaim(tokens, before.start, claim.end, movie, bound)) return;
    const n = claim.minutes;
    if (bound === "under" && runtime > n) findings.push(`says under ${n} minutes, runs ${runtime}`);
    if (bound === "over" && runtime < n) findings.push(`says over ${n} minutes, runs ${runtime}`);
    if (bound === "about" && Math.abs(n - runtime) > runtime * 0.1) findings.push(`says ${n} minutes, runs ${runtime}`);
  });
  return findings;
}

/** Reads "90 minutes", "90-minute", "90 min", "90min" and "90-plus minutes" at i. */
function readMinutes(tokens: Token[], i: number): { minutes: number; end: number; plus: boolean } | undefined {
  const token = tokens[i];
  const fused = /^(\d{1,3})(?:mins?|minutes?)$/.exec(token.lower);
  if (fused && token.kind === "word") return { minutes: Number(fused[1]), end: i, plus: false };
  if (token.kind !== "number" || !/^\d{1,3}$/.test(token.text) || Number(token.text) === 0) return undefined;
  let k = i + 1;
  let plus = false;
  if (tokens[k]?.text === "+" && tokens[k].glued) {
    plus = true;
    k++;
  } else if (joinedNext(tokens, i) && tokens[i + 2].lower === "plus") {
    plus = true;
    k = i + 3;
  } else if (tokens[k]?.lower === "plus") {
    plus = true;
    k++;
  }
  if (tokens[k]?.text === "-" && tokens[k].glued) k++;
  if (!MINUTE_WORDS.has(tokens[k]?.lower ?? "")) return undefined;
  return { minutes: Number(token.text), end: k, plus };
}

function boundBefore(tokens: Token[], i: number): { bound: Bound; start: number } {
  // "sub-90-minute", "over-150-minute".
  if (joinedPrev(tokens, i)) {
    const prefix = tokens[i - 2].lower;
    if (prefix === "sub" || prefix === "under") return { bound: "under", start: i - 2 };
    if (prefix === "over") return { bound: "over", start: i - 2 };
  }
  for (const [bound, phrase] of BOUND_PHRASES) {
    if (phraseEndsAt(tokens, i - 1, phrase)) return { bound, start: i - phrase.length };
  }
  return { bound: "about", start: i };
}

function boundAfter(tokens: Token[], end: number): Bound | undefined {
  return BOUND_AFTER.find(([, phrase]) => phraseAt(tokens, end + 1, phrase))?.[0];
}

/** Rules out a stretch of the title ("the first 20 minutes"), a range, or an episode of a film. */
function isRuntimeClaim(tokens: Token[], start: number, end: number, movie: Movie, bound: Bound): boolean {
  const before = tokens[start - 1];
  if (before && !before.boundary && RANGE_LINKS.has(before.lower) && tokens[start - 2]?.kind === "number") return false;
  let k = start - 1;
  while (k >= 0 && !tokens[k].boundary && RUNTIME_ADJECTIVES.has(tokens[k].lower)) k--;
  const lead = k >= 0 && !tokens[k].boundary ? tokens[k].lower : "";
  if (ELAPSED_BEFORE.has(lead)) return false;
  // "every 10 minutes" in a film; "each 22-minute episode" in a series.
  if ((lead === "each" || lead === "every") && movie.media_type !== "tv") return false;
  if (lead === "for" && !RUN_VERBS.has(tokens[k - 1]?.lower ?? "")) return false;
  if (lead === "in" && bound === "about" && !clauseHas(tokens, start, RUN_CUES)) return false;
  if (RUNTIME_SKIP_AFTER.has(wordAfter(tokens, end)) || clauseHas(tokens, start, PART_WORDS)) return false;
  // A series' runtime is per episode, so only a claim about episodes counts.
  const aboutEpisodes = clauseHas(tokens, start, EPISODE_WORDS);
  return movie.media_type === "tv" ? aboutEpisodes : !aboutEpisodes;
}

// Media type.

function mediaFindings({ tokens, movie, titleWords }: Context): string[] {
  const type = movie.media_type;
  if (type !== "tv" && type !== "movie") return [];
  const findings: string[] = [];
  tokens.forEach((token, i) => {
    if (token.kind !== "word" || token.muted) return;
    const base = token.lower.replace(/'s$/, "");
    if (titleWords.has(base)) return;
    if (type === "tv" && FILM_WORDS.has(base) && isMediaClaim(tokens, i, base)) findings.push(`says ${base}, is a series`);
    if (type === "movie" && SERIES_WORDS.has(base) && isMediaClaim(tokens, i, base)) findings.push(`says ${base}, is a film`);
    if (type === "movie" && SEASON_WORDS.has(base) && isSeasonClaim(tokens, i)) findings.push(`says ${base}, is a film`);
  });
  return findings;
}

function isMediaClaim(tokens: Token[], i: number, base: string): boolean {
  let start = i;
  if (joinedPrev(tokens, i)) {
    // "mini-series" and "docu-series" are series; "film-noir" and "made-for-TV" are not claims.
    if (base !== "series" || !SERIES_PREFIXES.has(tokens[i - 2].lower)) return false;
    start = i - 2;
  }
  if (joinedNext(tokens, i) || inProperName(tokens, start, i)) return false;
  const next = tokens[i + 1];
  if (next && !next.boundary && next.kind === "word") {
    const after = next.lower.replace(/'s$/, "");
    if (MODIFIED_NOUNS.has(after)) return false;
    // "the film Oldboy" names another title.
    if (isName(next, false)) return false;
    // "a series of murders", "a show of force".
    if (after === "of" && (base === "series" || base === "show")) return false;
    if (base === "show" && SHOW_VERB_FOLLOWERS.has(after)) return false;
  }
  const before = wordBefore(tokens, start);
  if (base === "show" && SHOW_NOT_AFTER.has(before)) return false;
  if (FILM_WORDS.has(base) && FILM_NOT_AFTER.has(before)) return false;
  return describesTitle(tokens, start);
}

/** "Season 2", "its first season", "two seasons"; never "awards season" or "four seasons". */
function isSeasonClaim(tokens: Token[], i: number): boolean {
  if (inProperName(tokens, i, i) || wordAfter(tokens, i) === "of") return false;
  const count = (token: Token | undefined) =>
    !!token && !token.boundary && ((token.kind === "number" && /^\d{1,2}$/.test(token.text)) || SEASON_COUNTS.has(token.lower));
  if (count(tokens[i + 1])) return true;
  const prev = tokens[joinedPrev(tokens, i) ? i - 2 : i - 1];
  return count(prev) || (!!prev && !prev.boundary && (ORDINALS.has(prev.lower) || prev.lower === "multi"));
}

// Language.

function languageFindings({ tokens, movie, titleWords }: Context): string[] {
  const language = movie.original_language?.trim().toLowerCase();
  if (!language) return [];
  const findings: string[] = [];
  tokens.forEach((token, i) => {
    const codes = token.kind === "word" ? LANGUAGES.get(token.lower) : undefined;
    if (!codes || codes.includes(language) || token.muted || titleWords.has(token.lower)) return;
    if (isLanguageClaim(tokens, i)) {
      findings.push(`says ${token.lower[0].toUpperCase()}${token.lower.slice(1)}, original language is ${language}`);
    }
  });
  return findings;
}

/** "in Korean", "a Korean-language drama", "a Korean thriller"; never "a Korean director" or "the Korean War". */
function isLanguageClaim(tokens: Token[], i: number): boolean {
  if (joinedPrev(tokens, i) || inProperName(tokens, i, i)) return false;
  if (joinedNext(tokens, i)) return tokens[i + 2].lower === "language" && describesTitle(tokens, i);
  if (wordBefore(tokens, i) === "in") {
    const next = tokens[i + 1];
    if (!next || next.boundary || next.kind === "punct" || FUNCTION_FOLLOWERS.has(next.lower)) return true;
  }
  return languageHeadFollows(tokens, i) && describesTitle(tokens, i);
}

function languageHeadFollows(tokens: Token[], i: number): boolean {
  for (let k = i + 1, steps = 0; k < tokens.length && steps < 3; k++, steps++) {
    const token = tokens[k];
    if (token.boundary || token.kind !== "word") return false;
    if (LANGUAGE_HEADS.has(token.lower) && !joinedNext(tokens, k)) return !modifiedNounFollows(tokens, k);
    // "a Korean crime thriller" counts; "a German war drama" and "a Korean family saga" may describe the setting.
    const genre = genreFormAt(tokens, k);
    if (!genre || genre.rule.notAfterName || genre.rule.genres.includes("Family")) return false;
    k = genre.end;
  }
  return false;
}

// Genres.

function genreFindings({ tokens, movie, titleWords }: Context): string[] {
  const genres = movie.genres ?? [];
  if (genres.length === 0) return [];
  const findings: string[] = [];
  for (let i = 0; i < tokens.length; i++) {
    if (tokens[i].kind !== "word") continue;
    const match = genreFormAt(tokens, i);
    if (!match) continue;
    const { rule, end } = match;
    const satisfied = rule.genres.some((genre) => genres.includes(genre));
    if (!satisfied && !(rule.moviesOnly && movie.media_type === "tv") && isGenreClaim(tokens, i, end, rule, titleWords)) {
      const said = tokens.slice(i, end + 1).map((t, k) => (k > 0 && !t.glued ? " " : "") + t.lower).join("");
      findings.push(`says ${said}, genres are ${genres.join(", ")}`);
    }
    i = end;
  }
  return findings;
}

function isGenreClaim(tokens: Token[], start: number, end: number, rule: GenreRule, titleWords: ReadonlySet<string>): boolean {
  const span = tokens.slice(start, end + 1);
  if (span.some((t) => t.muted || titleWords.has(t.lower))) return false;
  if (joinedPrev(tokens, start) || joinedNext(tokens, end) || inProperName(tokens, start, end)) return false;
  const before = tokens[start - 1];
  if (before && !before.boundary && before.kind === "word") {
    if (rule.notAfter?.has(before.lower)) return false;
    if (rule.notAfterName && CAPITALISED.test(before.text) && !before.sentenceStart) return false;
  }
  if (!describesTitle(tokens, start)) return false;
  if (modifiesHead(tokens, end, rule.heads ?? GENRE_HEADS)) return true;
  if (!rule.head) return false;
  if (!rule.adjective) return !modifiedNounFollows(tokens, end);
  const next = tokens[end + 1];
  return !next || next.boundary || next.kind !== "word" || FUNCTION_FOLLOWERS.has(next.lower);
}
