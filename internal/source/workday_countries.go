package source

import "strings"

// isCountryName reports whether name is a country (or territory) of the
// world, as Workday boards write them: "Germany", "United States of
// America", "Korea, Republic of". Case and outer spaces do not count.
//
// The Workday client uses it to recognise the country filter of a board,
// whatever the board calls that filter (see findCountryFacet).
func isCountryName(name string) bool {
	return worldCountryNames[strings.ToLower(strings.TrimSpace(name))]
}

// worldCountryNames holds every country of the world in lower case, with the
// other spellings seen on job boards. It is public knowledge and says
// nothing about which countries the owner wants.
var worldCountryNames = toSet(
	"afghanistan", "albania", "algeria", "andorra", "angola",
	"antigua and barbuda", "argentina", "armenia", "australia", "austria",
	"azerbaijan", "bahamas", "the bahamas", "bahrain", "bangladesh", "barbados", "belarus",
	"belgium", "belize", "benin", "bhutan", "bolivia",
	"bosnia and herzegovina", "botswana", "brazil", "brunei",
	"brunei darussalam", "bulgaria", "burkina faso", "burundi", "cabo verde",
	"cape verde", "cambodia", "cameroon", "canada",
	"central african republic", "chad", "chile", "china", "colombia",
	"comoros", "congo", "congo, democratic republic of the",
	"democratic republic of the congo", "costa rica", "cote d'ivoire",
	"côte d'ivoire", "ivory coast", "croatia", "cuba", "cyprus", "czechia",
	"czech republic", "denmark", "djibouti", "dominica",
	"dominican republic", "ecuador", "egypt", "el salvador",
	"equatorial guinea", "eritrea", "estonia", "eswatini", "ethiopia", "fiji",
	"finland", "france", "gabon", "gambia", "georgia", "germany", "ghana",
	"greece", "grenada", "guatemala", "guinea", "guinea-bissau", "guyana",
	"haiti", "honduras", "hong kong", "hong kong sar", "hungary", "iceland",
	"india", "indonesia", "iran", "iraq", "ireland", "israel", "italy",
	"jamaica", "japan", "jordan", "kazakhstan", "kenya", "kiribati",
	"korea", "korea, republic of", "republic of korea", "south korea",
	"north korea", "kosovo", "kuwait", "kyrgyzstan", "laos", "latvia",
	"lebanon", "lesotho", "liberia", "libya", "liechtenstein", "lithuania",
	"luxembourg", "macau", "macao", "madagascar", "malawi", "malaysia",
	"maldives", "mali", "malta", "marshall islands", "mauritania",
	"mauritius", "mexico", "micronesia", "moldova", "monaco", "mongolia",
	"montenegro", "morocco", "mozambique", "myanmar", "namibia", "nauru",
	"nepal", "netherlands", "the netherlands", "new zealand", "nicaragua",
	"niger", "nigeria", "north macedonia", "norway", "oman", "pakistan",
	"palau", "palestine", "panama", "papua new guinea", "paraguay", "peru",
	"philippines", "poland", "portugal", "puerto rico", "qatar", "romania",
	"russia", "russian federation", "rwanda", "saint kitts and nevis",
	"saint lucia", "saint vincent and the grenadines", "samoa", "san marino",
	"sao tome and principe", "saudi arabia", "senegal", "serbia",
	"seychelles", "sierra leone", "singapore", "slovakia", "slovenia",
	"solomon islands", "somalia", "south africa", "south sudan", "spain",
	"sri lanka", "sudan", "suriname", "sweden", "switzerland", "syria",
	"taiwan", "tajikistan", "tanzania", "thailand", "timor-leste", "togo",
	"tonga", "trinidad and tobago", "tunisia", "turkey", "türkiye",
	"turkmenistan", "tuvalu", "uganda", "ukraine", "united arab emirates",
	"united kingdom", "united states", "united states of america", "uruguay",
	"uzbekistan", "vanuatu", "vatican city", "venezuela", "vietnam",
	"viet nam", "yemen", "zambia", "zimbabwe",
)

// toSet turns a list of names into a set for quick lookups.
func toSet(names ...string) map[string]bool {
	set := make(map[string]bool, len(names))
	for _, name := range names {
		set[name] = true
	}
	return set
}
