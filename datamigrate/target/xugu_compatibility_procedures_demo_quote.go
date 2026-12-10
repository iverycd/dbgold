package target

import (
	"fmt"
	"strings"
)

func xuguDemoCalcQuote(schema string) xuguRoutineSpec {
	tables := []pgProcedureTable{
		{"detail", "pb_tb_baojiahistroydetail", strings.Fields("bjguid totalprice unitprice geshu jiegou")},
		{"history", "pingbiao_baojiahistroy", strings.Fields("bjguid bjtotal finalbaojia")},
	}
	declarations, lookup, identifiers := xuguRoutineWritableBindings(schema, tables)
	query := func(sql string) string { return xuguRoutineQuery(sql, identifiers) }
	body := declarations + "\n v_total NUMERIC(38,12);\nBEGIN\n" + lookup + fmt.Sprintf(`
 EXECUTE IMMEDIATE %s USING p_bjguid;
 EXECUTE IMMEDIATE %s INTO v_total USING p_bjguid;
 EXECUTE IMMEDIATE %s USING v_total,p_bjguid;
 EXECUTE IMMEDIATE %s INTO v_total USING p_bjguid;
 EXECUTE IMMEDIATE %s USING v_total,v_total,p_bjguid;
END;`,
		query(`UPDATE {{detail}} SET {{detail.totalprice}}=COALESCE({{detail.unitprice}},0)*COALESCE({{detail.geshu}},0) WHERE {{detail.bjguid}}=:1`),
		query(`SELECT SUM(COALESCE({{detail.totalprice}},0)) FROM {{detail}} WHERE {{detail.bjguid}}=:1 AND {{detail.jiegou}} LIKE '.%'`),
		query(`UPDATE {{detail}} SET {{detail.totalprice}}=COALESCE(:1,{{detail.totalprice}}) WHERE {{detail.bjguid}}=:2 AND INSTR({{detail.jiegou}},'.')=0`),
		query(`SELECT SUM(COALESCE({{detail.totalprice}},0)) FROM {{detail}} WHERE {{detail.bjguid}}=:1 AND INSTR({{detail.jiegou}},'.')=0`),
		query(`UPDATE {{history}} SET {{history.bjtotal}}=:1,{{history.finalbaojia}}=:2 WHERE {{history.bjguid}}=:3`))
	return newXuguProcedure(schema, "proc_pingbiao_calcbjinfo", "", "p_bjguid IN VARCHAR", body)
}

func xuguDemoQuoteDetails(schema string) xuguRoutineSpec {
	tables := []pgProcedureTable{
		{"lot", "pingbiao_biaoduan", strings.Fields("biaoduanguid baojiaround")},
		{"bidder", "pingbiao_kaibiaotoubiao", strings.Fields("rowguid danweiguid upr_date biaoduanguid toubiaototal danweiname iscanyupb")},
		{"history", "pingbiao_baojiahistroy", strings.Fields("bjguid bjnum danweiguid biaoduanguid bjtotal finalbaojia status isqianzhang attachconname bjr_name bjr_date danweiname")},
	}
	declarations, _, identifiers := xuguRoutineBindings(schema, tables)
	_, lookup, _ := xuguRoutineBindings(schema, tables[:2])
	_, historyLookup, _ := xuguRoutineBindings(schema, tables[2:])
	query := func(sql string) string { return xuguRoutineQuery(sql, identifiers) }
	// Single-round calls use the original bid and need no history table.
	body := declarations + "\n v_round INT;\nBEGIN\n" + lookup + fmt.Sprintf(`
 BEGIN
  EXECUTE IMMEDIATE %s INTO v_round USING p_biaoduanguid;
 EXCEPTION WHEN NO_DATA_FOUND THEN
  v_round := NULL;
 END;
 IF v_round>1 THEN
%s
  OPEN p_result FOR %s USING v_round,p_biaoduanguid;
 ELSE
  OPEN p_result FOR %s USING p_biaoduanguid;
 END IF;
END;`, query(`SELECT COALESCE(CAST({{lot.baojiaround}} AS INT),1) FROM {{lot}} WHERE {{lot.biaoduanguid}}=:1`),
		historyLookup, query(xuguDemoQuoteDetailsMultiple), query(xuguDemoQuoteDetailsSingle))
	return newXuguProcedure(schema, "pro_getbjdetails", "", xuguDemoLotParameters+", p_result IN OUT SYS_REFCURSOR DEFAULT NULL", body)
}

const xuguDemoQuoteDetailsSingle = `SELECT 1 AS "BJNum",b.{{bidder.rowguid}} AS "BJGuid",b.{{bidder.danweiguid}} AS "DanWeiGuid",
 '标书报价' AS "BJR_Name",b.{{bidder.upr_date}} AS "BJR_Date",b.{{bidder.biaoduanguid}} AS "BiaoDuanGuid",
 b.{{bidder.toubiaototal}} AS "BJTotal",b.{{bidder.toubiaototal}} AS "FinalBaoJia",b.{{bidder.danweiname}} AS "DanWeiName",
 '1' AS "Status",'1' AS "IsQianZhang",'' AS "AttachGuid",'' AS "AttachConName"
 FROM {{bidder}} b WHERE b.{{bidder.biaoduanguid}}=:1`

// Rank submitted quotes within each bidder and round. A bidder without a
// submitted quote starts at the original price and carries it forward.
const xuguDemoQuoteDetailsMultiple = `SELECT "BJNum","BJGuid","DanWeiGuid","BJR_Name","BJR_Date","BiaoDuanGuid","BJTotal","FinalBaoJia","DanWeiName",
 "IsQianZhang","Status","AttachGuid","AttachConName" FROM (
 SELECT r.round_num AS "BJNum",
  CASE WHEN h.{{history.bjnum}} IS NULL THEN b.{{bidder.rowguid}} ELSE h.{{history.bjguid}} END AS "BJGuid",
  b.{{bidder.danweiguid}} AS "DanWeiGuid",
  CASE WHEN h.{{history.bjnum}} IS NULL THEN '标书报价' ELSE h.{{history.bjr_name}} END AS "BJR_Name",
  CAST(CASE WHEN h.{{history.bjnum}} IS NULL THEN b.{{bidder.upr_date}} ELSE h.{{history.bjr_date}} END AS DATETIME(0)) AS "BJR_Date",
  b.{{bidder.biaoduanguid}} AS "BiaoDuanGuid",
  CAST(CASE WHEN h.{{history.bjnum}} IS NULL THEN COALESCE(b.{{bidder.toubiaototal}},0)
   WHEN REGEXP_LIKE(CAST(h.{{history.bjtotal}} AS VARCHAR),'[^0-9.]') THEN 0
   ELSE COALESCE(CAST(NULLIF(CAST(h.{{history.bjtotal}} AS VARCHAR),'') AS NUMERIC(18,2)),0) END AS NUMERIC(18,2)) AS "BJTotal",
  CAST(CASE WHEN h.{{history.bjnum}} IS NULL THEN COALESCE(b.{{bidder.toubiaototal}},0)
   WHEN REGEXP_LIKE(CAST(h.{{history.finalbaojia}} AS VARCHAR),'[^0-9.]') THEN 0
   ELSE COALESCE(CAST(NULLIF(CAST(h.{{history.finalbaojia}} AS VARCHAR),'') AS NUMERIC(18,2)),0) END AS NUMERIC(18,2)) AS "FinalBaoJia",
  CASE WHEN h.{{history.bjnum}} IS NULL THEN b.{{bidder.danweiname}} ELSE h.{{history.danweiname}} END AS "DanWeiName",
  CASE WHEN h.{{history.bjnum}} IS NULL THEN '1' ELSE CAST(h.{{history.isqianzhang}} AS VARCHAR) END AS "IsQianZhang",
  CASE WHEN h.{{history.bjnum}} IS NULL THEN '1' ELSE CAST(h.{{history.status}} AS VARCHAR) END AS "Status",
  CASE WHEN h.{{history.bjnum}} IS NULL THEN '' ELSE h.{{history.bjguid}} END AS "AttachGuid",
  CASE WHEN h.{{history.bjnum}} IS NULL THEN '' ELSE h.{{history.attachconname}} END AS "AttachConName",
  ROW_NUMBER() OVER (PARTITION BY b.{{bidder.rowguid}},r.round_num ORDER BY CAST(h.{{history.bjnum}} AS INT) DESC,h.{{history.bjguid}}) AS rn
 FROM {{bidder}} b
 CROSS JOIN (SELECT LEVEL AS round_num FROM DUAL CONNECT BY LEVEL<=:1) r
 LEFT JOIN {{history}} h
  ON h.{{history.biaoduanguid}}=b.{{bidder.biaoduanguid}} AND h.{{history.danweiguid}}=b.{{bidder.danweiguid}}
  AND CAST(h.{{history.bjnum}} AS INT) BETWEEN 2 AND r.round_num AND CAST(h.{{history.status}} AS VARCHAR)='1'
 WHERE b.{{bidder.biaoduanguid}}=:2 AND CAST(b.{{bidder.iscanyupb}} AS VARCHAR)='1'
) ranked WHERE rn=1 ORDER BY "BJTotal" NULLS FIRST`
