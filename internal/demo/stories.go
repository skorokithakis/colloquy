package demo

// Each story takes more than a minute to read aloud. It must stay under the 32
// phrases, here sentences, that a session queues for speech.

const englishStory = "Once there was a small lighthouse on a rocky island, far from any busy harbour. " +
	"Its keeper was an old woman called Marina, who had lived there for thirty years. " +
	"Every evening she climbed the narrow stairs, cleaned the great lens and lit the lamp. " +
	"Hardly any ships passed that way, but she never missed a single night. " +
	"One winter, a storm arrived that was louder than any she could remember. " +
	"The waves broke over the garden wall and carried away her little wooden boat. " +
	"In the middle of the night, she heard a faint knocking at the door. " +
	"On the step stood a young heron, soaked through and holding one wing at a strange angle. " +
	"Marina wrapped it in her warmest blanket and set it down beside the stove. " +
	"For three weeks she shared her soup, her stories and most of her sardines. " +
	"The heron listened politely, although it clearly preferred the sardines. " +
	"When spring came, the bird stretched both wings, circled the tower twice and flew away. " +
	"Marina told herself that this was exactly what she had hoped for. " +
	"Still, the kitchen felt much too quiet that evening. " +
	"Months passed, and then one foggy night the lamp suddenly went out. " +
	"She had no spare wick, and somewhere in the darkness a fishing boat was sounding its horn. " +
	"Just then there was a tapping at the window. " +
	"It was the heron, carrying a long, dry reed in its beak. " +
	"Marina trimmed the reed, soaked it in oil and coaxed the flame back to life. " +
	"The boat turned away from the rocks just in time. " +
	"From then on, the heron returned every autumn and stayed until the sardines ran out. " +
	"And the fishermen, who never learned why, began leaving an extra basket at her door."

const greekStory = "Μια φορά κι έναν καιρό υπήρχε ένας μικρός φάρος σε ένα βραχώδες νησί, μακριά από κάθε λιμάνι. " +
	"Φύλακάς του ήταν η κυρά Μαρίνα, που ζούσε εκεί τριάντα ολόκληρα χρόνια. " +
	"Κάθε απόγευμα ανέβαινε τη στενή σκάλα, καθάριζε τον μεγάλο φακό και άναβε τη λάμπα. " +
	"Σπάνια περνούσε καράβι από εκεί, όμως εκείνη δεν έχασε ούτε μία νύχτα. " +
	"Έναν χειμώνα ξέσπασε μια καταιγίδα πιο δυνατή από όσες θυμόταν. " +
	"Τα κύματα πέρασαν πάνω από τον τοίχο του κήπου και πήραν τη μικρή ξύλινη βάρκα της. " +
	"Μέσα στη νύχτα άκουσε ένα αδύναμο χτύπημα στην πόρτα. " +
	"Στο κατώφλι στεκόταν ένας νεαρός ερωδιός, μούσκεμα και με το ένα φτερό στραβό. " +
	"Η Μαρίνα τον τύλιξε στην πιο ζεστή της κουβέρτα και τον έβαλε δίπλα στη σόμπα. " +
	"Για τρεις εβδομάδες μοιράστηκε μαζί του τη σούπα, τις κουβέντες και σχεδόν όλες τις σαρδέλες της. " +
	"Ο ερωδιός άκουγε ευγενικά, αν και φανερά προτιμούσε τις σαρδέλες. " +
	"Όταν ήρθε η άνοιξη, άνοιξε τα φτερά του, έκανε δύο κύκλους γύρω από τον πύργο και έφυγε. " +
	"Η Μαρίνα είπε στον εαυτό της ότι αυτό ακριβώς ευχόταν. " +
	"Κι όμως, εκείνο το βράδυ η κουζίνα ήταν υπερβολικά ήσυχη. " +
	"Πέρασαν μήνες, ώσπου μια νύχτα με ομίχλη η λάμπα έσβησε ξαφνικά. " +
	"Δεν είχε δεύτερο φιτίλι, και κάπου στο σκοτάδι ένα ψαροκάικο σφύριζε. " +
	"Τότε ακούστηκε ένα ταπ ταπ στο παράθυρο. " +
	"Ήταν ο ερωδιός, με ένα μακρύ, στεγνό καλάμι στο ράμφος του. " +
	"Η Μαρίνα έκοψε το καλάμι, το βούτηξε στο λάδι και ζωντάνεψε ξανά τη φλόγα. " +
	"Το καΐκι έστριψε μακριά από τα βράχια την τελευταία στιγμή. " +
	"Από τότε ο ερωδιός γύριζε κάθε φθινόπωρο και έμενε ώσπου να τελειώσουν οι σαρδέλες. " +
	"Και οι ψαράδες, που ποτέ δεν έμαθαν το γιατί, άρχισαν να αφήνουν ένα καλάθι παραπάνω στην πόρτα της."
