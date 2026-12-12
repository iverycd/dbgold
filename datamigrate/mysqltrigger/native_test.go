package mysqltrigger

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNativeTriggerRewrite(t *testing.T) {
	body := "BEGIN /* Src.Old */ INSERT INTO Src.Logs(ID,msg) SELECT Orders.ID,'Src.Logs; NEW.ID' FROM Src.Orders, Src.Items WHERE Items.ID=NEW.ID; CALL Src.Refresh(OLD.ID); END"
	got, refs, err := RewriteNative(body, "", "Src", "D`st", true)
	require.NoError(t, err)
	require.Equal(t, "BEGIN /* Src.Old */ INSERT INTO `D``st`.`logs`(ID,msg) SELECT `orders`.ID,'Src.Logs; NEW.ID' FROM `D``st`.`orders`, `D``st`.`items` WHERE `items`.ID=NEW.`id`; CALL `D``st`.Refresh(OLD.`id`); END", got)
	require.Equal(t, []NativeReference{{"table", "Logs", true}, {"table", "Orders", true}, {"table", "Items", true}, {"procedure", "Refresh", true}}, refs)
	got, refs, err = RewriteNative("SET NEW.\"Out\" = EXTRACT(YEAR FROM OLD.Dt) + \"Src\".\"Score\"(NEW.ID)", "ANSI_QUOTES,NO_BACKSLASH_ESCAPES", "Src", "Dst", true)
	require.NoError(t, err)
	require.Equal(t, "SET NEW.`out` = EXTRACT(YEAR FROM OLD.`dt`) + `Dst`.\"Score\"(NEW.`id`)", got)
	require.Contains(t, refs, NativeReference{"function", "Score", true})
	for _, ref := range refs {
		require.NotEqual(t, "table", ref.Kind)
	}
}
func TestNativeTriggerRejectsAmbiguousDependencies(t *testing.T) {
	for _, body := range []string{"INSERT INTO Other.Log VALUES (1)", "UPDATE Orders, Other.Details SET Orders.n=1", "CALL Other.Run()", "SET NEW.v=Other.fn(NEW.id)", "SET NEW.v=1 /*!50000 + 2 */", "SET NEW.v='broken", "SET NEW.v=()("} {
		_, _, err := RewriteNative(body, "", "Src", "Dst", false)
		require.Error(t, err, body)
	}
}
