package query

// The validator allows only the built-in functions, operators and TABLESAMPLE methods
// listed here. Anything else is rejected, including functions created in the customer
// database, so an unknown name can never run.
//
// A name belongs here only if calling it cannot:
//   - run SQL passed as a string (ts_stat, ts_rewrite, query_to_xml)
//   - sleep, take locks or signal other sessions
//   - read server files, settings or other sessions' activity
//   - change session state that outlives the transaction (setseed, set_config)
//   - reveal server details (version, inet_server_addr)
//
// Names are matched exactly. The parser has already lower-cased unquoted identifiers,
// so a quoted name with capitals is a different function and is rejected.

var allowedFunctions = setOf(
	// Aggregates.
	"count", "sum", "avg", "min", "max", "any_value", "every", "bool_and", "bool_or",
	"bit_and", "bit_or", "bit_xor", "string_agg", "array_agg",
	"json_agg", "jsonb_agg", "json_object_agg", "jsonb_object_agg",
	"stddev", "stddev_pop", "stddev_samp", "variance", "var_pop", "var_samp",
	"corr", "covar_pop", "covar_samp", "regr_avgx", "regr_avgy", "regr_count",
	"regr_intercept", "regr_r2", "regr_slope", "regr_sxx", "regr_sxy", "regr_syy",
	"percentile_cont", "percentile_disc", "mode", "range_agg", "range_intersect_agg",

	// Window functions.
	"row_number", "rank", "dense_rank", "percent_rank", "cume_dist", "ntile",
	"lag", "lead", "first_value", "last_value", "nth_value",

	// Math.
	"abs", "cbrt", "ceil", "ceiling", "degrees", "div", "exp", "factorial", "floor",
	"gcd", "lcm", "ln", "log", "log10", "min_scale", "mod", "pi", "power", "radians",
	"random", "round", "scale", "sign", "sqrt", "trim_scale", "trunc", "width_bucket",
	"acos", "asin", "atan", "atan2", "cos", "cot", "sin", "tan",
	"acosd", "asind", "atand", "atan2d", "cosd", "cotd", "sind", "tand",
	"sinh", "cosh", "tanh", "asinh", "acosh", "atanh",

	// Strings. btrim, ltrim, rtrim, position, overlay, substring and similar_to_escape
	// are also what TRIM, POSITION, OVERLAY, SUBSTRING and SIMILAR TO parse into.
	"ascii", "bit_length", "btrim", "char_length", "character_length", "chr", "concat",
	"concat_ws", "format", "initcap", "left", "length", "lower", "lpad", "ltrim", "md5",
	"normalize", "is_normalized", "octet_length", "overlay", "position", "quote_ident",
	"quote_literal", "quote_nullable", "regexp_count", "regexp_instr", "regexp_like",
	"regexp_match", "regexp_matches", "regexp_replace", "regexp_split_to_array",
	"regexp_split_to_table", "regexp_substr", "repeat", "replace", "reverse", "right",
	"rpad", "rtrim", "similar_to_escape", "split_part", "starts_with", "string_to_array",
	"string_to_table", "strpos", "substr", "substring", "to_hex", "translate", "unistr",
	"upper", "encode", "decode", "sha224", "sha256", "sha384", "sha512",

	// Formatting.
	"to_char", "to_date", "to_number", "to_timestamp",

	// Date and time. extract, timezone and overlaps are also what EXTRACT, AT TIME ZONE
	// and OVERLAPS parse into.
	"age", "clock_timestamp", "date_add", "date_bin", "date_part", "date_subtract",
	"date_trunc", "extract", "isfinite", "justify_days", "justify_hours",
	"justify_interval", "make_date", "make_interval", "make_time", "make_timestamp",
	"make_timestamptz", "now", "overlaps", "statement_timestamp", "timeofday",
	"timezone", "transaction_timestamp",

	// JSON.
	"to_json", "to_jsonb", "array_to_json", "row_to_json",
	"json_build_array", "jsonb_build_array", "json_build_object", "jsonb_build_object",
	"json_object", "jsonb_object", "json_array_length", "jsonb_array_length",
	"json_each", "jsonb_each", "json_each_text", "jsonb_each_text",
	"json_extract_path", "jsonb_extract_path", "json_extract_path_text", "jsonb_extract_path_text",
	"json_object_keys", "jsonb_object_keys", "json_array_elements", "jsonb_array_elements",
	"json_array_elements_text", "jsonb_array_elements_text", "json_typeof", "jsonb_typeof",
	"json_strip_nulls", "jsonb_strip_nulls", "jsonb_pretty", "jsonb_set", "jsonb_insert",
	"jsonb_path_exists", "jsonb_path_match", "jsonb_path_query", "jsonb_path_query_array",
	"jsonb_path_query_first", "json_to_record", "jsonb_to_record", "json_to_recordset",
	"jsonb_to_recordset",

	// Arrays and set-returning helpers.
	"array_append", "array_cat", "array_dims", "array_fill", "array_length", "array_lower",
	"array_ndims", "array_position", "array_positions", "array_prepend", "array_remove",
	"array_replace", "array_to_string", "array_upper", "cardinality", "trim_array",
	"unnest", "generate_series", "generate_subscripts",

	// Ranges.
	"isempty", "lower_inc", "upper_inc", "lower_inf", "upper_inf", "range_merge",
	"int4range", "int8range", "numrange", "tsrange", "tstzrange", "daterange",

	// Full-text search, without ts_stat and ts_rewrite (both run SQL from a string).
	"to_tsvector", "to_tsquery", "plainto_tsquery", "phraseto_tsquery",
	"websearch_to_tsquery", "ts_rank", "ts_rank_cd", "ts_headline", "setweight",
	"strip", "tsvector_to_array", "array_to_tsvector", "numnode", "querytree",

	// Type conversion written as a function call, for example date(ordered_at).
	"bool", "int2", "int4", "int8", "float4", "float8", "numeric", "text", "varchar",
	"date", "time", "timestamp", "timestamptz", "interval",

	// Values about the query itself.
	"pg_typeof", "num_nulls", "num_nonnulls", "current_database", "current_schema",
	"gen_random_uuid",
)

// allowedOperators are built-in operator names: arithmetic, comparison, text, pattern
// matching, JSON, arrays, ranges, bits and full-text search. A_Expr nodes for LIKE,
// ILIKE, SIMILAR TO, IN, IS DISTINCT FROM and NULLIF carry these names too.
var allowedOperators = setOf(
	"+", "-", "*", "/", "%", "^", "@", "|/", "||/",
	"=", "<>", "<", ">", "<=", ">=",
	"||",
	"~~", "!~~", "~~*", "!~~*", "~", "!~", "~*", "!~*",
	"->", "->>", "#>", "#>>", "@>", "<@", "?", "?|", "?&", "#-", "@?", "@@",
	"&&", "&<", "&>", "<<", ">>", "-|-",
	"&", "|", "#", "!!", "<->",
)

// allowedSampleMethods are the built-in TABLESAMPLE methods. Extension methods such as
// system_time are excluded.
var allowedSampleMethods = setOf("bernoulli", "system")

func setOf(names ...string) map[string]bool {
	m := make(map[string]bool, len(names))
	for _, n := range names {
		m[n] = true
	}
	return m
}
