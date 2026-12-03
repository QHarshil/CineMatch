import assert from "node:assert/strict";
import { describe, it } from "node:test";
import type { Movie } from "../../frontend/src/types/movie.ts";
import { reasonContradictions } from "./reasons.ts";

function title(fields: Partial<Movie> & Pick<Movie, "title" | "genres" | "release_year" | "runtime">): Movie {
  return {
    id: fields.title.toLowerCase(),
    tmdb_id: 1,
    overview: "",
    poster_path: "",
    vote_average: 7.9,
    popularity: 50,
    media_type: "movie",
    original_language: "en",
    ...fields,
  };
}

const INCEPTION = title({ title: "Inception", genres: ["Action", "Science Fiction", "Adventure"], release_year: 2010, runtime: 148 });
const PRISONERS = title({ title: "Prisoners", genres: ["Drama", "Thriller", "Crime"], release_year: 2013, runtime: 153 });
const PARASITE = title({ title: "Parasite", genres: ["Comedy", "Thriller", "Drama"], release_year: 2019, runtime: 133, original_language: "ko" });
const TERMINATOR = title({ title: "The Terminator", genres: ["Action", "Thriller", "Science Fiction"], release_year: 1984, runtime: 108 });
const ARRIVAL = title({ title: "Arrival", genres: ["Drama", "Science Fiction", "Mystery"], release_year: 2016, runtime: 116 });
const DUNKIRK = title({ title: "Dunkirk", genres: ["War", "Action", "Drama"], release_year: 2017, runtime: 107 });
const DEVOTION = title({ title: "Devotion", genres: ["War", "Drama", "History"], release_year: 2022, runtime: 139 });
const SNOWPIERCER = title({ title: "Snowpiercer", genres: ["Action", "Science Fiction", "Drama"], release_year: 2013, runtime: 126 });
const THE_GRUDGE = title({ title: "The Grudge", genres: ["Horror", "Mystery", "Thriller"], release_year: 2004, runtime: 92 });
const BRIDGE_OF_SPIES = title({ title: "Bridge of Spies", genres: ["Thriller", "Drama", "History"], release_year: 2015, runtime: 141 });
const ORDINARY_PEOPLE = title({ title: "Ordinary People", genres: ["Drama"], release_year: 1980, runtime: 124 });
const SPIRITED_AWAY = title({ title: "Spirited Away", genres: ["Animation", "Family", "Fantasy"], release_year: 2001, runtime: 125, original_language: "ja" });
const AMELIE = title({ title: "Amélie", genres: ["Comedy", "Romance"], release_year: 2001, runtime: 122, original_language: "fr" });
const GOOD_BAD_UGLY = title({ title: "The Good, the Bad and the Ugly", genres: ["Western"], release_year: 1966, runtime: 161, original_language: "it" });
const INFERNAL_AFFAIRS = title({ title: "Infernal Affairs", genres: ["Crime", "Thriller", "Mystery"], release_year: 2002, runtime: 101, original_language: "cn" });
const LITTLE_FOREST = title({ title: "Little Forest", genres: ["Drama"], release_year: 2018, runtime: 103, original_language: "ko" });
const TRUMAN_SHOW = title({ title: "The Truman Show", genres: ["Comedy", "Drama"], release_year: 1998, runtime: 103 });
const NINETEEN_SEVENTEEN = title({ title: "1917", genres: ["War", "History", "Drama"], release_year: 2019, runtime: 119 });
const BLADE_RUNNER_2049 = title({ title: "Blade Runner 2049", genres: ["Science Fiction", "Drama"], release_year: 2017, runtime: 164 });
const MAMMA_MIA = title({ title: "Mamma Mia!", genres: ["Comedy", "Romance", "Music"], release_year: 2008, runtime: 108 });
const PLANET_EARTH = title({ title: "Planet Earth", genres: ["Documentary"], release_year: 2006, runtime: 50, media_type: "tv" });
const BREAKING_BAD = title({ title: "Breaking Bad", genres: ["Drama", "Crime"], release_year: 2008, runtime: 47, media_type: "tv" });
const SQUID_GAME = title({ title: "Squid Game", genres: ["Action & Adventure", "Mystery", "Drama"], release_year: 2021, runtime: 54, media_type: "tv", original_language: "ko" });
const STRANGER_THINGS = title({ title: "Stranger Things", genres: ["Drama", "Mystery", "Sci-Fi & Fantasy"], release_year: 2016, runtime: 51, media_type: "tv" });
const THE_OFFICE = title({ title: "The Office", genres: ["Comedy"], release_year: 2005, runtime: 22, media_type: "tv" });
const FARGO = title({ title: "Fargo", genres: ["Crime", "Drama"], release_year: 2014, runtime: 53, media_type: "tv" });
const THAT_70S_SHOW = title({ title: "That '70s Show", genres: ["Comedy"], release_year: 1998, runtime: 22, media_type: "tv" });
const GONE_GIRL = title({ title: "Gone Girl", genres: ["Mystery", "Thriller", "Drama"], release_year: 2014, runtime: 149 });
const INTERSTELLAR = title({ title: "Interstellar", genres: ["Adventure", "Drama", "Science Fiction"], release_year: 2014, runtime: 169 });
const NO_COUNTRY = title({ title: "No Country for Old Men", genres: ["Crime", "Drama", "Thriller"], release_year: 2007, runtime: 122 });
const BAND_OF_BROTHERS = title({ title: "Band of Brothers", genres: ["War & Politics", "Drama", "Action & Adventure"], release_year: 2001, runtime: 60, media_type: "tv" });

const PRISONERS_GENRES = "genres are Drama, Thriller, Crime";

type Case = [reason: string, movie: Movie, expected: string[]];

function check(cases: Case[]): void {
  for (const [reason, movie, expected] of cases) {
    it(`${movie.title}: ${JSON.stringify(reason)}`, () => assert.deepEqual(reasonContradictions(reason, movie), expected));
  }
}

describe("release years", () => {
  check([
    ["A mind-bending heist film from 2012.", INCEPTION, ["says 2012, released 2010"]],
    ["This 2003 sci-fi epic folds dreams inside dreams.", INCEPTION, ["says 2003, released 2010"]],
    ["Released in 2008, it rewards a second viewing.", INCEPTION, ["says 2008, released 2010"]],
    ["Nolan's 2014 epic of layered dreams.", INCEPTION, ["says 2014, released 2010"]],
    ["Villeneuve's 2015 abduction thriller.", PRISONERS, ["says 2015, released 2013"]],
    ["Inception (2012) is a dream heist.", INCEPTION, ["says 2012, released 2010"]],
    ["A mind-bending heist film from 2010.", INCEPTION, []],
    ["Inception (2010) is a dream heist.", INCEPTION, []],
    ["After Memento (2000), Nolan built this dream heist.", INCEPTION, []],
    ["(Memento, 2000) showed the same puzzle-box instincts.", INCEPTION, []],
    ["For fans of Oldboy (2003), a twisty heist film.", INCEPTION, []],
    ["A soldier's story in 1940, told in three timelines.", DUNKIRK, []],
    ["A war film about the 1940 evacuation.", DUNKIRK, []],
    ["Set in 1940, a tense war film from 2017.", DUNKIRK, []],
    ["Won Best Picture at the 2020 Oscars.", PARASITE, []],
    ["Blade Runner 2049 fans will find the same hush here.", ARRIVAL, []],
    ["1917 is a one-shot war film from 2019.", NINETEEN_SEVENTEEN, []],
    ["A 2017 sequel set in 2049.", BLADE_RUNNER_2049, []],
    ["Ran from 2008 to 2013 across five seasons.", BREAKING_BAD, []],
    ["Its 2010 season is the high point of the run.", BREAKING_BAD, []],
    ["A $2000 budget would not cover one scene.", INCEPTION, []],
    ["Restages the 1983 heist with real menace.", PRISONERS, []],
    ["A 1984-style surveillance thriller.", PRISONERS, []],
    ["Kubrick's 2001 is the obvious touchstone for this space epic.", INTERSTELLAR, []],
  ]);
});

describe("decades", () => {
  check([
    ["A lean 90s sci-fi thriller.", TERMINATOR, ["says the 90s, released 1984"]],
    ["A 1970s sci-fi classic.", TERMINATOR, ["says the 1970s, released 1984"]],
    ["This '70s classic still thrills.", TERMINATOR, ["says the 70s, released 1984"]],
    ["A cult classic from the nineties.", TERMINATOR, ["says the nineties, released 1984"]],
    ["Released in the late 90s to little fanfare.", TERMINATOR, ["says the 90s, released 1984"]],
    ["A lean 80s sci-fi thriller.", TERMINATOR, []],
    ["A 1980s sci-fi classic from the mid-80s.", TERMINATOR, []],
    ["A Sci-Fi & Fantasy series set in the 1980s.", STRANGER_THINGS, []],
    ["An 80s-style horror homage with synth music.", STRANGER_THINGS, []],
    ["Pure 80s nostalgia for anyone who grew up then.", STRANGER_THINGS, []],
    ["A family drama about a man in his 70s.", ORDINARY_PEOPLE, []],
    ["A boy comes of age in the 1950s.", ORDINARY_PEOPLE, []],
    ["Rated in the 90s on Rotten Tomatoes.", ORDINARY_PEOPLE, []],
    ["A 1990's thriller about a missing child.", title({ ...PRISONERS, release_year: 1995 }), []],
    ["The 80s horror vibe of a Spielberg film, but scarier.", PRISONERS, []],
  ]);
});

describe("runtime", () => {
  check([
    ["A 90-minute dream heist.", INCEPTION, ["says 90 minutes, runs 148"]],
    ["A brisk 100 min ride through layered dreams.", INCEPTION, ["says 100 minutes, runs 148"]],
    ["Clocks in under 120 minutes.", INCEPTION, ["says under 120 minutes, runs 148"]],
    ["Less than 100 minutes long and never slack.", INCEPTION, ["says under 100 minutes, runs 148"]],
    ["An epic at over 160 minutes.", INCEPTION, ["says over 160 minutes, runs 148"]],
    ["A tight 95min puzzle.", INCEPTION, ["says 95 minutes, runs 148"]],
    ["An over-160-minute epic.", INCEPTION, ["says over 160 minutes, runs 148"]],
    ["A sprawling 150-minute puzzle.", INCEPTION, []],
    ["Runs about 140 minutes.", INCEPTION, []],
    ["Comes in under 150 minutes.", INCEPTION, []],
    ["No more than 150 minutes, and every one counts.", INCEPTION, []],
    ["The first 20 minutes set up the rules.", INCEPTION, []],
    ["The final 30 minutes are relentless.", INCEPTION, []],
    ["A 10-minute zero-gravity fight sequence.", INCEPTION, []],
    ["Every 10 minutes brings a new twist.", INCEPTION, []],
    ["Twenty minutes in, the rules change for good.", INCEPTION, []],
    ["Runs 100 to 110 minutes depending on the cut.", INCEPTION, []],
    ["A 90-minute heist.", title({ ...INCEPTION, runtime: 0 }), []],
    ["Each 22-minute episode flies by.", THE_OFFICE, []],
    ["Each 45-minute episode is a slow burn.", THE_OFFICE, ["says 45 minutes, runs 22"]],
    ["Episodes run under 20 minutes.", THE_OFFICE, ["says under 20 minutes, runs 22"]],
    ["A 90-minute finale caps the run.", THE_OFFICE, []],
    ["Binge a 60-minute stretch on a weeknight.", THE_OFFICE, []],
  ]);
});

describe("media type", () => {
  check([
    ["A gripping crime film about a chemistry teacher.", BREAKING_BAD, ["says film, is a series"]],
    ["This movie never lets up.", BREAKING_BAD, ["says movie, is a series"]],
    ["A TV movie with real bite.", BREAKING_BAD, ["says movie, is a series"]],
    ["A twisty sci-fi series that rewards rewatching.", INCEPTION, ["says series, is a film"]],
    ["This show bends reality.", INCEPTION, ["says show, is a film"]],
    ["A tense miniseries of nested heists.", INCEPTION, ["says miniseries, is a film"]],
    ["Its second season raises the stakes.", INCEPTION, ["says season, is a film"]],
    ["Season 2 doubles down on the heist.", INCEPTION, ["says season, is a film"]],
    ["A crime series with a film-noir feel.", BREAKING_BAD, []],
    ["Film buffs will love this crime series.", BREAKING_BAD, []],
    ["The film's dark humor carries over.", FARGO, []],
    ["An anthology crime series inspired by the 1996 film.", FARGO, []],
    ["Shows how dreams can be engineered.", INCEPTION, []],
    ["Steals the show as a heist film.", INCEPTION, []],
    ["A series of nested dream heists.", INCEPTION, []],
    ["The final film in Leone's Dollars series, a sprawling western.", GOOD_BAD_UGLY, []],
    ["Awards season favorite with a showstopping score.", INCEPTION, []],
    ["A quiet Korean drama across four seasons.", LITTLE_FOREST, []],
    ["A one-man show for its lead.", PRISONERS, []],
    ["A satire with a show at its center.", TRUMAN_SHOW, []],
    ["A gripping film.", title({ ...BREAKING_BAD, media_type: undefined }), []],
  ]);
});

describe("language", () => {
  check([
    ["A tense Korean thriller about a missing girl.", PRISONERS, ["says Korean, original language is en"]],
    ["A French comedy about a con family.", PARASITE, ["says French, original language is ko"]],
    ["Told in Mandarin with English subtitles.", PARASITE, ["says Mandarin, original language is ko"]],
    ["A Spanish-language drama of class.", PARASITE, ["says Spanish, original language is ko"]],
    ["A Japanese animated film about a lost girl.", title({ ...SPIRITED_AWAY, original_language: "zh" }), ["says Japanese, original language is zh"]],
    ["A Korean thriller with a vicious comic streak.", PARASITE, []],
    ["A Japanese animated fantasy.", SPIRITED_AWAY, []],
    ["An Italian western.", GOOD_BAD_UGLY, []],
    ["A Cantonese crime thriller.", INFERNAL_AFFAIRS, []],
    ["A Chinese crime thriller.", INFERNAL_AFFAIRS, []],
    ["Korean director Bong Joon-ho's English-language debut on a frozen train.", SNOWPIERCER, []],
    ["A Korean War film about two navy pilots.", DEVOTION, []],
    ["A Japanese ghost story told through an American family.", THE_GRUDGE, []],
    ["Steeped in French New Wave style.", PRISONERS, []],
    ["A German war drama about a submarine crew.", DUNKIRK, []],
    ["A Korean thriller.", title({ ...PRISONERS, original_language: undefined }), []],
  ]);
});

describe("genres", () => {
  check([
    ["A slow-burn horror film.", PRISONERS, [`says horror, ${PRISONERS_GENRES}`]],
    ["A sharp romantic comedy.", PRISONERS, [`says romantic, ${PRISONERS_GENRES}`, `says comedy, ${PRISONERS_GENRES}`]],
    ["An animated film about grief.", PRISONERS, [`says animated, ${PRISONERS_GENRES}`]],
    ["A cerebral sci-fi thriller.", PRISONERS, [`says sci-fi, ${PRISONERS_GENRES}`]],
    ["A documentary about a kidnapping.", PRISONERS, [`says documentary, ${PRISONERS_GENRES}`]],
    ["A western about a father's revenge.", PRISONERS, [`says western, ${PRISONERS_GENRES}`]],
    ["A brutal war drama.", PRISONERS, [`says war, ${PRISONERS_GENRES}`]],
    ["A musical about a missing girl.", PRISONERS, [`says musical, ${PRISONERS_GENRES}`]],
    ["A dark fantasy epic.", PRISONERS, [`says fantasy, ${PRISONERS_GENRES}`]],
    ["A family film for a rainy night.", PRISONERS, [`says family, ${PRISONERS_GENRES}`]],
    ["A mystery thriller in a dream.", INCEPTION, ["says mystery, genres are Action, Science Fiction, Adventure", "says thriller, genres are Action, Science Fiction, Adventure"]],
    ["A Korean comedy series.", SQUID_GAME, ["says comedy, genres are Action & Adventure, Mystery, Drama"]],
    ["A science fiction classic.", TERMINATOR, []],
    ["A sci-fi series about a missing boy.", STRANGER_THINGS, []],
    ["A fantasy series with a small-town heart.", STRANGER_THINGS, []],
    ["An action-packed adventure series.", SQUID_GAME, []],
    ["A war drama that follows Easy Company.", BAND_OF_BROTHERS, []],
    ["A Korean thriller series with brutal games.", SQUID_GAME, []],
    ["A horror series in all but name.", STRANGER_THINGS, []],
    ["A nature documentary series.", PLANET_EARTH, []],
    ["A jukebox musical on a Greek island.", MAMMA_MIA, []],
    ["A drama with horror trappings.", PRISONERS, []],
    ["A crime drama with a film-noir feel and thriller elements.", ORDINARY_PEOPLE, [`says crime, genres are Drama`]],
    ["A family drama about grief.", ORDINARY_PEOPLE, []],
    ["A revenge fantasy with a sharp edge.", PRISONERS, []],
    ["A Cold War spy thriller.", BRIDGE_OF_SPIES, []],
    ["Horror fans will find plenty to love in this thriller.", PRISONERS, []],
    ["Jarmusch's Mystery Train comes to mind.", PRISONERS, []],
    ["A thriller with a haunting musical score.", PRISONERS, []],
    ["A Korean thriller that won over Western audiences.", PARASITE, []],
    ["A horror-tinged crime drama.", PRISONERS, []],
    ["A sci-fi-flavored thriller.", PRISONERS, []],
    ["A tense thriller.", title({ ...PRISONERS, genres: [] }), []],
    ["A crime thriller about a vanished wife.", GONE_GIRL, []],
    ["A mystery series about a missing boy.", BREAKING_BAD, []],
  ]);
});

describe("negated and comparative phrases", () => {
  check([
    ["Not a horror film, but a slow-burn thriller.", PRISONERS, []],
    ["It has none of the gore of a horror film.", PRISONERS, []],
    ["Without the gore of a slasher or a horror movie.", PRISONERS, []],
    ["Less violent than most horror films, closer to a crime drama.", PRISONERS, []],
    ["Unlike Oldboy (2003), it isn't a Korean film.", PRISONERS, []],
    ["Rather than a sci-fi epic, a grounded crime drama.", PRISONERS, []],
    ["More crime drama than horror.", PRISONERS, []],
    ["Never a 90-minute romp.", PRISONERS, []],
    ["Like Oldboy, a 2003 Korean revenge thriller, it hits hard.", PRISONERS, []],
    ["If you want a romantic comedy, look elsewhere.", PRISONERS, []],
    ["A remake of the 2003 Korean original.", title({ ...PRISONERS, title: "Oldboy" }), []],
    ["The Coens' bleak crime thriller is a western in all but name.", NO_COUNTRY, []],
    ["It is kind of a horror film at times.", PRISONERS, []],
    ["A western at heart, then a crime thriller.", NO_COUNTRY, []],
    ["Not a horror film, but a romantic comedy.", PRISONERS, [`says romantic, ${PRISONERS_GENRES}`, `says comedy, ${PRISONERS_GENRES}`]],
  ]);
});

/** A copy of backend/assistant/grounding.go describeTitle, the reason Go writes when the model gave none. */
function describeTitle(m: Movie): string {
  const kind = m.media_type === "tv" ? "series" : "film";
  let text = m.genres.length > 0 ? `${m.genres.slice(0, 2).join(" and ")} ${kind}` : kind[0].toUpperCase() + kind.slice(1);
  if (m.release_year > 0) text += ` from ${m.release_year}`;
  if (m.vote_average > 0) text += `, rated ${m.vote_average.toFixed(1)}`;
  return `${text}.`;
}

describe("describeTitle reasons", () => {
  it("matches the Go format", () => {
    assert.equal(describeTitle(STRANGER_THINGS), "Drama and Mystery series from 2016, rated 7.9.");
    assert.equal(describeTitle(title({ ...INCEPTION, genres: [], release_year: 0, vote_average: 0 })), "Film.");
  });

  const fixtures: Movie[] = [
    INCEPTION, PRISONERS, PARASITE, TERMINATOR, ARRIVAL, DUNKIRK, DEVOTION, SNOWPIERCER, THE_GRUDGE,
    BRIDGE_OF_SPIES, ORDINARY_PEOPLE, SPIRITED_AWAY, AMELIE, GOOD_BAD_UGLY, INFERNAL_AFFAIRS,
    LITTLE_FOREST, TRUMAN_SHOW, NINETEEN_SEVENTEEN, BLADE_RUNNER_2049, MAMMA_MIA, PLANET_EARTH,
    BREAKING_BAD, SQUID_GAME, STRANGER_THINGS, THE_OFFICE, FARGO, THAT_70S_SHOW, BAND_OF_BROTHERS,
    title({ title: "The Mandalorian", genres: ["Sci-Fi & Fantasy", "Action & Adventure"], release_year: 2019, runtime: 40, media_type: "tv" }),
    title({ title: "Chernobyl", genres: ["War & Politics", "Drama"], release_year: 2019, runtime: 65, media_type: "tv" }),
    title({ title: "Bluey", genres: ["Kids", "Animation"], release_year: 2018, runtime: 7, media_type: "tv" }),
    title({ title: "Coco", genres: ["Family", "Animation", "Fantasy"], release_year: 2017, runtime: 105 }),
    title({ title: "Interstellar", genres: ["Science Fiction", "Adventure"], release_year: 2014, runtime: 169, vote_average: 0 }),
    title({ title: "Hamilton", genres: ["Music", "History", "Drama"], release_year: 2020, runtime: 160 }),
    title({ title: "Holiday Special", genres: ["TV Movie", "Romance"], release_year: 2021, runtime: 84 }),
    title({ title: "Untitled", genres: [], release_year: 0, runtime: 0, media_type: "tv", vote_average: 0 }),
    title({ title: "Unknown Type", genres: ["Western", "Horror"], release_year: 1970, runtime: 90, media_type: undefined }),
  ];
  for (const movie of fixtures) {
    const reason = describeTitle(movie);
    it(`${movie.title}: ${JSON.stringify(reason)}`, () => assert.deepEqual(reasonContradictions(reason, movie), []));
  }
});

describe("unicode and punctuation", () => {
  check([
    ["A \u201990s sci-fi classic.", TERMINATOR, ["says the 90s, released 1984"]],
    ["It isn\u2019t a horror film.", PRISONERS, []],
    ["A 90\u00A0minute heist.", INCEPTION, ["says 90 minutes, runs 148"]],
    ["A 90\u2011minute heist.", INCEPTION, ["says 90 minutes, runs 148"]],
    ["Aired 2008\u20132013 on AMC.", BREAKING_BAD, []],
    ["Not a horror film \u2013 a crime thriller.", PRISONERS, []],
    ["A crime thriller\u2014not a horror film.", PRISONERS, []],
    ["Not a thriller\u2014a romantic comedy.", PRISONERS, [`says romantic, ${PRISONERS_GENRES}`, `says comedy, ${PRISONERS_GENRES}`]],
    ["Am\u00E9lie (2001) is a whimsical French comedy.", AMELIE, []],
    ["Ame\u0301lie (2001) is a whimsical French comedy.", AMELIE, []],
    ["Amelie (2003) is a whimsical French comedy.", AMELIE, ["says 2003, released 2001"]],
    ["After \u201COldboy\u201D (2003), this is the tensest thriller around.", PRISONERS, []],
    ["*Oldboy* (2003) fans will feel at home.", PRISONERS, []],
    ["A \uFF12\uFF10\uFF11\uFF12 thriller.", PRISONERS, ["says 2012, released 2013"]],
    ["A KOREAN THRILLER.", PRISONERS, ["says Korean, original language is en"]],
    ["A tense\u200B thriller from 2013 \u{1F3AC}", PRISONERS, []],
    ["Classic '70s hangout comedy from 1998.", THAT_70S_SHOW, []],
    ["A satire.", title({ ...TRUMAN_SHOW, title: "" }), []],
    ["", PRISONERS, []],
  ]);
});
