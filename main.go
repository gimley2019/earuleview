package main

import (
	"context"
	"encoding/csv"
	"fmt"
	"html/template"
	"io"
	"log"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-echarts/go-echarts/v2/charts"
	"github.com/go-echarts/go-echarts/v2/opts"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
	"gonum.org/v1/gonum/floats"
	"gonum.org/v1/gonum/mat"
	"gonum.org/v1/gonum/stat"
)

var client *mongo.Client

type MadPeriod struct {
	Symbol             string  `bson:"symbol"`
	Madsum             float64 `bson:"madsum"`
	TrailingReturn     float64 `bson:"trailingreturn"` // Note: typo in DB
	ProspectiveReturn  float64 `bson:"prospectivereturn"`
	Retstd             float64 `bson:"retstd"`
	Iv365rankchangepct float64 `bson:"iv365rankchangepct"`
	Ivquartilestart    float64 `bson:"ivquartilestart"`
	MFI                float64 `bson:"mfi"`
}

type SummaryStats struct {
	N      int
	Mean   float64
	StdDev float64
	Min    float64
	Max    float64
	Median float64
}

type RegressionResult struct {
	Symbol           string
	N                int
	Coefficients     []float64 // [intercept, β1_madsum, β2_trailing]
	StdErrors        []float64
	TStats           []float64
	PValues          []float64
	RSquared         float64
	AdjustedRSquared float64
	FStatistic       float64
	FPValue          float64
	ResidualStdError float64
	Equation         string
	MadsumStats      SummaryStats
	TrailingStats    SummaryStats
	ProspectiveStats SummaryStats
	Residuals        []float64
	FittedValues     []float64
	// Diagnostic tests
	JarqueBeraTest     float64
	JarqueBeraPValue   float64
	BreuschPaganTest   float64
	BreuschPaganPValue float64
}

type PageData struct {
	Title   string
	Symbols []string
	Error   string
}

type ResultsData struct {
	Title     string
	Symbol    string
	Result    *RegressionResult
	Error     string
	ChartHTML template.HTML
}

func main() {
	// Connect to MongoDB
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	clientOptions := options.Client().ApplyURI("mongodb://192.168.1.101:27017")
	var err error
	client, err = mongo.Connect(ctx, clientOptions)
	if err != nil {
		log.Fatal(err)
	}

	err = client.Ping(ctx, nil)
	if err != nil {
		log.Fatal(err)
	}

	log.Println("Connected to MongoDB at 192.168.1.101:27017")

	// Set up HTTP handlers
	http.HandleFunc("/", homeHandler)
	http.HandleFunc("/analyze", analyzeHandler)
	http.HandleFunc("/export", exportHandler)

	// Start server
	log.Println("Starting earuleview server on http://localhost:8084")
	log.Fatal(http.ListenAndServe(":8084", nil))
}

func homeHandler(w http.ResponseWriter, r *http.Request) {
	// Get list of unique symbols
	collection := client.Database("x5db").Collection("madperiods")
	symbols, err := collection.Distinct(context.TODO(), "symbol", bson.M{})

	data := PageData{
		Title: "EA Rule Viewer - Regression Analysis",
	}

	if err != nil {
		data.Error = "Error retrieving symbols: " + err.Error()
		log.Printf("Error getting symbols: %v", err)
	} else {
		// Convert interface{} to []string
		for _, sym := range symbols {
			if str, ok := sym.(string); ok {
				data.Symbols = append(data.Symbols, str)
			}
		}
		sort.Strings(data.Symbols)
	}

	tmpl, err := template.ParseFS(builtinPages, "templates/index.html")
	if err != nil {
		http.Error(w, "Template error: "+err.Error(), http.StatusInternalServerError)
		log.Printf("Template error: %v", err)
		return
	}

	err = tmpl.Execute(w, data)
	if err != nil {
		http.Error(w, "Template execution error: "+err.Error(), http.StatusInternalServerError)
		log.Printf("Template execution error: %v", err)
	}
}

func analyzeHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	symbol := r.FormValue("symbol")
	if symbol == "" {
		http.Error(w, "Symbol parameter required", http.StatusBadRequest)
		return
	}

	// Fetch data
	collection := client.Database("x5db").Collection("madperiods")
	var filter bson.M
	if symbol == "ALL" {
		filter = bson.M{}
	} else {
		filter = bson.M{"symbol": symbol}
	}

	cursor, err := collection.Find(context.TODO(), filter)
	if err != nil {
		renderError(w, symbol, "Database error: "+err.Error())
		return
	}
	defer cursor.Close(context.TODO())

	var data []MadPeriod
	for cursor.Next(context.TODO()) {
		var period MadPeriod
		if err := cursor.Decode(&period); err != nil {
			continue
		}
		data = append(data, period)
	}

	if len(data) == 0 {
		renderError(w, symbol, "No data found for symbol: "+symbol)
		return
	}

	// Perform regression analysis
	result := performRegression(symbol, data)

	var errorMsg string
	if result == nil {
		// Regression failed, but we'll still show charts and descriptive stats
		errorMsg = "Regression analysis failed: Data may have insufficient variation or perfect collinearity between predictors. Showing descriptive statistics and data visualization only."

		// Create a minimal result with just descriptive statistics
		// Extract values for each variable
		madsumVals := make([]float64, len(data))
		trailingVals := make([]float64, len(data))
		prospectiveVals := make([]float64, len(data))
		for i, d := range data {
			madsumVals[i] = d.Madsum
			trailingVals[i] = d.TrailingReturn
			prospectiveVals[i] = d.ProspectiveReturn
		}

		result = &RegressionResult{
			Symbol:           symbol,
			N:                len(data),
			MadsumStats:      calculateSummaryStats(madsumVals),
			TrailingStats:    calculateSummaryStats(trailingVals),
			ProspectiveStats: calculateSummaryStats(prospectiveVals),
		}
	}

	// Generate charts (will handle nil regression coefficients)
	chartHTML := generateCharts(data, result)

	// Render results
	resultsData := ResultsData{
		Title:     "Regression Analysis Results",
		Symbol:    symbol,
		Result:    result,
		ChartHTML: template.HTML(chartHTML),
		Error:     errorMsg,
	}

	tmpl, err := template.ParseFS(builtinPages, "templates/results.html")
	if err != nil {
		http.Error(w, "Template error: "+err.Error(), http.StatusInternalServerError)
		log.Printf("Template error: %v", err)
		return
	}

	err = tmpl.Execute(w, resultsData)
	if err != nil {
		http.Error(w, "Template execution error: "+err.Error(), http.StatusInternalServerError)
		log.Printf("Template execution error: %v", err)
	}
}

func performRegression(symbol string, data []MadPeriod) *RegressionResult {
	n := len(data)

	// Extract variables
	y := make([]float64, n)
	x1 := make([]float64, n) // madsum
	x2 := make([]float64, n) // trailing return
	x3 := make([]float64, n) // iv365rankchangepct
	x4 := make([]float64, n) // ivquartilestart
	x5 := make([]float64, n) // mfi

	for i, d := range data {
		y[i] = d.ProspectiveReturn
		x1[i] = d.Madsum
		x2[i] = d.TrailingReturn
		x3[i] = d.Iv365rankchangepct
		x4[i] = d.Ivquartilestart
		x5[i] = d.MFI
	}

	// Build design matrix X = [1, x1, x2, x3, x4, x5]
	X := mat.NewDense(n, 6, nil)
	for i := 0; i < n; i++ {
		X.Set(i, 0, 1.0)   // intercept
		X.Set(i, 1, x1[i]) // madsum
		X.Set(i, 2, x2[i]) // trailing return
		X.Set(i, 3, x3[i]) // iv365rankchangepct
		X.Set(i, 4, x4[i]) // ivquartilestart
		X.Set(i, 5, x5[i]) // mfi
	}

	// Y vector
	Y := mat.NewVecDense(n, y)

	// Solve for coefficients: β = (X'X)^(-1) X'y
	var xtx mat.Dense
	xtx.Mul(X.T(), X)

	var xtxInv mat.Dense
	err := xtxInv.Inverse(&xtx)
	if err != nil {
		log.Printf("Error inverting matrix for %s: %v (data may have insufficient variation or collinearity)", symbol, err)
		// Return empty result to indicate failure
		return nil
	}

	var xty mat.VecDense
	xty.MulVec(X.T(), Y)

	var beta mat.VecDense
	beta.MulVec(&xtxInv, &xty)

	coefficients := []float64{beta.AtVec(0), beta.AtVec(1), beta.AtVec(2), beta.AtVec(3), beta.AtVec(4), beta.AtVec(5)}

	// Calculate fitted values and residuals
	var fitted mat.VecDense
	fitted.MulVec(X, &beta)

	fittedValues := make([]float64, n)
	residuals := make([]float64, n)
	for i := 0; i < n; i++ {
		fittedValues[i] = fitted.AtVec(i)
		residuals[i] = y[i] - fittedValues[i]
	}

	// Calculate SSE, SST, SSR
	yMean := stat.Mean(y, nil)
	var sse, sst float64
	for i := 0; i < n; i++ {
		sse += residuals[i] * residuals[i]
		sst += (y[i] - yMean) * (y[i] - yMean)
	}
	ssr := sst - sse

	// R-squared
	rSquared := ssr / sst

	// Adjusted R-squared
	k := 5 // number of predictors (madsum, trailingreturn, iv365rankchangepct, ivquartilestart, mfi)
	adjRSquared := 1 - ((1-rSquared)*(float64(n)-1))/(float64(n)-float64(k)-1)

	// Residual standard error
	residualStdError := math.Sqrt(sse / float64(n-k-1))

	// Standard errors of coefficients
	variance := sse / float64(n-k-1)
	stdErrors := make([]float64, 6)
	for i := 0; i < 6; i++ {
		stdErrors[i] = math.Sqrt(variance * xtxInv.At(i, i))
	}

	// t-statistics and p-values
	tStats := make([]float64, 6)
	pValues := make([]float64, 6)
	df := float64(n - k - 1)
	for i := 0; i < 6; i++ {
		tStats[i] = coefficients[i] / stdErrors[i]
		pValues[i] = 2 * (1 - tCDF(math.Abs(tStats[i]), df))
	}

	// F-statistic
	fStat := (ssr / float64(k)) / (sse / float64(n-k-1))
	fPValue := 1 - fCDF(fStat, float64(k), df)

	// Summary statistics
	madsumStats := calculateSummaryStats(x1)
	trailingStats := calculateSummaryStats(x2)
	prospectiveStats := calculateSummaryStats(y)

	// Diagnostic tests
	jbTest, jbPValue := jarqueBeraTest(residuals)
	bpTest, bpPValue := breuschPaganTest(X, residuals, variance)

	equation := fmt.Sprintf("prospectivereturn = %.6f + %.6f*madsum + %.6f*trailingreturn + %.6f*iv365rankchangepct + %.6f*ivquartilestart + %.6f*mfi",
		coefficients[0], coefficients[1], coefficients[2], coefficients[3], coefficients[4], coefficients[5])

	return &RegressionResult{
		Symbol:             symbol,
		N:                  n,
		Coefficients:       coefficients,
		StdErrors:          stdErrors,
		TStats:             tStats,
		PValues:            pValues,
		RSquared:           rSquared,
		AdjustedRSquared:   adjRSquared,
		FStatistic:         fStat,
		FPValue:            fPValue,
		ResidualStdError:   residualStdError,
		Equation:           equation,
		MadsumStats:        madsumStats,
		TrailingStats:      trailingStats,
		ProspectiveStats:   prospectiveStats,
		Residuals:          residuals,
		FittedValues:       fittedValues,
		JarqueBeraTest:     jbTest,
		JarqueBeraPValue:   jbPValue,
		BreuschPaganTest:   bpTest,
		BreuschPaganPValue: bpPValue,
	}
}

func calculateSummaryStats(data []float64) SummaryStats {
	sorted := make([]float64, len(data))
	copy(sorted, data)
	sort.Float64s(sorted)

	mean := stat.Mean(data, nil)
	stdDev := stat.StdDev(data, nil)
	min := floats.Min(data)
	max := floats.Max(data)

	var median float64
	if len(sorted)%2 == 0 {
		median = (sorted[len(sorted)/2-1] + sorted[len(sorted)/2]) / 2
	} else {
		median = sorted[len(sorted)/2]
	}

	return SummaryStats{
		N:      len(data),
		Mean:   mean,
		StdDev: stdDev,
		Min:    min,
		Max:    max,
		Median: median,
	}
}

// Statistical distribution functions
func tCDF(t, df float64) float64 {
	// Approximation of Student's t CDF
	x := df / (df + t*t)
	return 1 - 0.5*incompleteBeta(df/2, 0.5, x)
}

func fCDF(f, df1, df2 float64) float64 {
	// Approximation of F CDF
	x := df2 / (df2 + df1*f)
	return incompleteBeta(df2/2, df1/2, x)
}

func incompleteBeta(a, b, x float64) float64 {
	// Simplified incomplete beta function approximation
	if x <= 0 {
		return 0
	}
	if x >= 1 {
		return 1
	}
	// Use series expansion for small x
	return math.Pow(x, a) * math.Pow(1-x, b) / (a * beta(a, b))
}

func beta(a, b float64) float64 {
	return math.Gamma(a) * math.Gamma(b) / math.Gamma(a+b)
}

// Jarque-Bera test for normality
func jarqueBeraTest(residuals []float64) (float64, float64) {
	n := float64(len(residuals))
	mean := stat.Mean(residuals, nil)

	// Calculate skewness and kurtosis
	var m2, m3, m4 float64
	for _, r := range residuals {
		diff := r - mean
		m2 += diff * diff
		m3 += diff * diff * diff
		m4 += diff * diff * diff * diff
	}
	m2 /= n
	m3 /= n
	m4 /= n

	skewness := m3 / math.Pow(m2, 1.5)
	kurtosis := m4 / (m2 * m2)

	// JB statistic
	jb := (n / 6) * (skewness*skewness + 0.25*(kurtosis-3)*(kurtosis-3))

	// Chi-square approximation with df=2
	pValue := 1 - chiSquareCDF(jb, 2)

	return jb, pValue
}

// Breusch-Pagan test for heteroscedasticity
func breuschPaganTest(X *mat.Dense, residuals []float64, variance float64) (float64, float64) {
	n, _ := X.Dims()

	// Square the residuals
	u2 := make([]float64, n)
	for i := 0; i < n; i++ {
		u2[i] = residuals[i] * residuals[i]
	}

	// Regress u^2 on X
	Y := mat.NewVecDense(n, u2)

	var xtx mat.Dense
	xtx.Mul(X.T(), X)

	var xtxInv mat.Dense
	if err := xtxInv.Inverse(&xtx); err != nil {
		return 0, 1
	}

	var xty mat.VecDense
	xty.MulVec(X.T(), Y)

	var beta mat.VecDense
	beta.MulVec(&xtxInv, &xty)

	// Calculate SSR for auxiliary regression
	var fitted mat.VecDense
	fitted.MulVec(X, &beta)

	u2Mean := stat.Mean(u2, nil)
	var ssr float64
	for i := 0; i < n; i++ {
		ssr += (fitted.AtVec(i) - u2Mean) * (fitted.AtVec(i) - u2Mean)
	}

	// BP statistic = n * R^2 from auxiliary regression
	var sst float64
	for i := 0; i < n; i++ {
		sst += (u2[i] - u2Mean) * (u2[i] - u2Mean)
	}

	r2 := ssr / sst
	bp := float64(n) * r2

	// Chi-square with df = number of predictors (2)
	pValue := 1 - chiSquareCDF(bp, 2)

	return bp, pValue
}

func chiSquareCDF(x, df float64) float64 {
	// Approximation using incomplete gamma function
	return incompleteBeta(df/2, 0.5, x/(x+df))
}

func renderError(w http.ResponseWriter, symbol, errMsg string) {
	data := ResultsData{
		Title:  "Regression Analysis Results",
		Symbol: symbol,
		Error:  errMsg,
	}

	tmpl, err := template.ParseFS(builtinPages, "templates/results.html")
	if err != nil {
		http.Error(w, "Template error: "+err.Error(), http.StatusInternalServerError)
		return
	}

	tmpl.Execute(w, data)
}

func exportHandler(w http.ResponseWriter, r *http.Request) {
	symbol := r.URL.Query().Get("symbol")
	if symbol == "" {
		http.Error(w, "Symbol parameter required", http.StatusBadRequest)
		return
	}

	// Fetch data
	collection := client.Database("x5db").Collection("madperiods")
	var filter bson.M
	if symbol == "ALL" {
		filter = bson.M{}
	} else {
		filter = bson.M{"symbol": symbol}
	}

	cursor, err := collection.Find(context.TODO(), filter)
	if err != nil {
		http.Error(w, "Database error", http.StatusInternalServerError)
		return
	}
	defer cursor.Close(context.TODO())

	var data []MadPeriod
	for cursor.Next(context.TODO()) {
		var period MadPeriod
		if err := cursor.Decode(&period); err != nil {
			continue
		}
		data = append(data, period)
	}

	if len(data) == 0 {
		http.Error(w, "No data found", http.StatusNotFound)
		return
	}

	// Perform regression
	result := performRegression(symbol, data)

	// Set CSV headers
	w.Header().Set("Content-Type", "text/csv")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=regression_%s.csv", symbol))

	writer := csv.NewWriter(w)
	defer writer.Flush()

	// Write regression results
	writer.Write([]string{"Regression Analysis Results"})
	writer.Write([]string{"Symbol", symbol})
	writer.Write([]string{"N", strconv.Itoa(result.N)})
	writer.Write([]string{})

	writer.Write([]string{"Coefficients"})
	writer.Write([]string{"Variable", "Coefficient", "Std Error", "t-stat", "p-value"})
	writer.Write([]string{"Intercept", fmt.Sprintf("%.6f", result.Coefficients[0]),
		fmt.Sprintf("%.6f", result.StdErrors[0]),
		fmt.Sprintf("%.4f", result.TStats[0]),
		fmt.Sprintf("%.4f", result.PValues[0])})
	writer.Write([]string{"madsum", fmt.Sprintf("%.6f", result.Coefficients[1]),
		fmt.Sprintf("%.6f", result.StdErrors[1]),
		fmt.Sprintf("%.4f", result.TStats[1]),
		fmt.Sprintf("%.4f", result.PValues[1])})
	writer.Write([]string{"trailingreturn", fmt.Sprintf("%.6f", result.Coefficients[2]),
		fmt.Sprintf("%.6f", result.StdErrors[2]),
		fmt.Sprintf("%.4f", result.TStats[2]),
		fmt.Sprintf("%.4f", result.PValues[2])})
	writer.Write([]string{})

	writer.Write([]string{"Model Statistics"})
	writer.Write([]string{"R-squared", fmt.Sprintf("%.6f", result.RSquared)})
	writer.Write([]string{"Adjusted R-squared", fmt.Sprintf("%.6f", result.AdjustedRSquared)})
	writer.Write([]string{"F-statistic", fmt.Sprintf("%.4f", result.FStatistic)})
	writer.Write([]string{"F p-value", fmt.Sprintf("%.4f", result.FPValue)})
	writer.Write([]string{"Residual Std Error", fmt.Sprintf("%.6f", result.ResidualStdError)})
	writer.Write([]string{})

	writer.Write([]string{"Diagnostic Tests"})
	writer.Write([]string{"Jarque-Bera Test", fmt.Sprintf("%.4f", result.JarqueBeraTest)})
	writer.Write([]string{"JB p-value", fmt.Sprintf("%.4f", result.JarqueBeraPValue)})
	writer.Write([]string{"Breusch-Pagan Test", fmt.Sprintf("%.4f", result.BreuschPaganTest)})
	writer.Write([]string{"BP p-value", fmt.Sprintf("%.4f", result.BreuschPaganPValue)})
	writer.Write([]string{})

	writer.Write([]string{"Data with Predictions"})
	writer.Write([]string{"Symbol", "madsum", "trailingreturn", "prospectivereturn", "fitted", "residual"})
	for i, d := range data {
		writer.Write([]string{
			d.Symbol,
			fmt.Sprintf("%.6f", d.Madsum),
			fmt.Sprintf("%.6f", d.TrailingReturn),
			fmt.Sprintf("%.6f", d.ProspectiveReturn),
			fmt.Sprintf("%.6f", result.FittedValues[i]),
			fmt.Sprintf("%.6f", result.Residuals[i]),
		})
	}
}

func generateCharts(data []MadPeriod, result *RegressionResult) string {
	// Create scatter plot for madsum vs prospectivereturn
	chart1 := createScatterChart("madsum", "prospectivereturn", data, result, 0)

	// Create scatter plot for trailingreturn vs prospectivereturn
	chart2 := createScatterChart("tralingreturn", "prospectivereturn", data, result, 1)

	// Create scatter plot for retstd vs prospectivereturn
	chart3 := createScatterChart("retstd", "prospectivereturn", data, result, -1)

	// Create scatter plot for iv365rankchangepct vs prospectivereturn
	chart5 := createScatterChart("iv365rankchangepct", "prospectivereturn", data, result, -1)

	// Create scatter plot for ivquartilestart vs prospectivereturn
	chart6 := createScatterChart("ivquartilestart", "prospectivereturn", data, result, -1)

	// Create scatter plot for mfi vs prospectivereturn
	chart7 := createScatterChart("mfi", "prospectivereturn", data, result, -1)

	// Combine charts into HTML - wrap each in its own div
	var htmlBuilder strings.Builder

	htmlBuilder.WriteString("<div style='width: 100%; display: block; margin-bottom: 40px;'>")
	chart1.Render(io.Writer(&htmlBuilder))
	htmlBuilder.WriteString("</div>")

	htmlBuilder.WriteString("<div style='width: 100%; display: block; margin-bottom: 40px;'>")
	chart2.Render(io.Writer(&htmlBuilder))
	htmlBuilder.WriteString("</div>")

	htmlBuilder.WriteString("<div style='width: 100%; display: block; margin-bottom: 40px;'>")
	chart3.Render(io.Writer(&htmlBuilder))
	htmlBuilder.WriteString("</div>")

	htmlBuilder.WriteString("<div style='width: 100%; display: block; margin-bottom: 40px;'>")
	chart5.Render(io.Writer(&htmlBuilder))
	htmlBuilder.WriteString("</div>")

	htmlBuilder.WriteString("<div style='width: 100%; display: block; margin-bottom: 40px;'>")
	chart6.Render(io.Writer(&htmlBuilder))
	htmlBuilder.WriteString("</div>")

	htmlBuilder.WriteString("<div style='width: 100%; display: block; margin-bottom: 40px;'>")
	chart7.Render(io.Writer(&htmlBuilder))
	htmlBuilder.WriteString("</div>")

	// Only create residual plot if we have residuals (regression succeeded)
	if len(result.Residuals) > 0 && len(result.FittedValues) > 0 {
		chart4 := createResidualPlot(result)
		htmlBuilder.WriteString("<div style='width: 100%; display: block; margin-bottom: 40px;'>")
		chart4.Render(io.Writer(&htmlBuilder))
		htmlBuilder.WriteString("</div>")
	}

	return htmlBuilder.String()
}

func createScatterChart(xVar, yVar string, data []MadPeriod, result *RegressionResult, predictorIdx int) *charts.Scatter {
	scatter := charts.NewScatter()
	scatter.SetGlobalOptions(
		charts.WithInitializationOpts(opts.Initialization{
			Width:  "1300px",
			Height: "500px",
		}),
		charts.WithTitleOpts(opts.Title{
			Title: fmt.Sprintf("%s vs %s", xVar, yVar),
		}),
		charts.WithXAxisOpts(opts.XAxis{
			Name: xVar,
			Type: "value",
		}),
		charts.WithYAxisOpts(opts.YAxis{
			Name: yVar,
			Type: "value",
		}),
		charts.WithTooltipOpts(opts.Tooltip{Show: opts.Bool(true)}),
		charts.WithLegendOpts(opts.Legend{Show: opts.Bool(true)}),
	)

	// Prepare data points
	var scatterData []opts.ScatterData
	nanCount := 0
	infCount := 0
	for _, d := range data {
		var xVal float64
		if xVar == "madsum" {
			xVal = d.Madsum
		} else if xVar == "retstd" {
			xVal = d.Retstd
		} else if xVar == "iv365rankchangepct" {
			xVal = d.Iv365rankchangepct
		} else if xVar == "ivquartilestart" {
			xVal = d.Ivquartilestart
		} else if xVar == "mfi" {
			xVal = d.MFI
		} else {
			xVal = d.TrailingReturn
		}

		// Check for invalid values
		if math.IsNaN(xVal) || math.IsNaN(d.ProspectiveReturn) {
			nanCount++
			continue
		}
		if math.IsInf(xVal, 0) || math.IsInf(d.ProspectiveReturn, 0) {
			infCount++
			continue
		}

		scatterData = append(scatterData, opts.ScatterData{
			Value:      []interface{}{xVal, d.ProspectiveReturn},
			SymbolSize: 5,
		})
	}

	if nanCount > 0 || infCount > 0 {
		log.Printf("Chart %s: skipped %d NaN and %d Inf values", xVar, nanCount, infCount)
	}
	scatter.AddSeries("Actual", scatterData)

	// Add regression line only if we have coefficients (regression succeeded)
	if len(result.Coefficients) > 0 && len(result.FittedValues) > 0 {
		// Calculate min/max for x
		var xValues []float64
		for _, d := range data {
			var xVal float64
			if xVar == "madsum" {
				xVal = d.Madsum
			} else if xVar == "retstd" {
				xVal = d.Retstd
			} else if xVar == "iv365rankchangepct" {
				xVal = d.Iv365rankchangepct
			} else if xVar == "ivquartilestart" {
				xVal = d.Ivquartilestart
			} else if xVar == "mfi" {
				xVal = d.MFI
			} else {
				xVal = d.TrailingReturn
			}
			xValues = append(xValues, xVal)
		}
		minX := floats.Min(xValues)
		maxX := floats.Max(xValues)

		// Generate regression line points
		lineData := make([]opts.LineData, 100)
		step := (maxX - minX) / 99
		for i := 0; i < 100; i++ {
			x := minX + float64(i)*step
			var y float64
			if predictorIdx == 0 {
				// madsum: use mean of trailing return
				y = result.Coefficients[0] + result.Coefficients[1]*x + result.Coefficients[2]*result.TrailingStats.Mean
			} else {
				// trailing return: use mean of madsum
				y = result.Coefficients[0] + result.Coefficients[1]*result.MadsumStats.Mean + result.Coefficients[2]*x
			}
			lineData[i] = opts.LineData{Value: []interface{}{x, y}}
		}

		// Note: go-echarts doesn't mix Scatter and Line easily, so we'll add fitted points as another series
		var fittedData []opts.ScatterData
		for i, d := range data {
			var xVal float64
			if xVar == "madsum" {
				xVal = d.Madsum
			} else {
				xVal = d.TrailingReturn
			}
			fittedData = append(fittedData, opts.ScatterData{
				Value:      []interface{}{xVal, result.FittedValues[i]},
				SymbolSize: 3,
			})
		}

		scatter.AddSeries("Fitted", fittedData, charts.WithItemStyleOpts(opts.ItemStyle{Color: "red"}))
	}

	return scatter
}

func createResidualPlot(result *RegressionResult) *charts.Scatter {
	scatter := charts.NewScatter()
	scatter.SetGlobalOptions(
		charts.WithInitializationOpts(opts.Initialization{
			Width:  "1300px",
			Height: "500px",
		}),
		charts.WithTitleOpts(opts.Title{
			Title: "Residual Plot",
		}),
		charts.WithXAxisOpts(opts.XAxis{
			Name: "Fitted Values",
			Type: "value",
		}),
		charts.WithYAxisOpts(opts.YAxis{
			Name: "Residuals",
			Type: "value",
		}),
		charts.WithTooltipOpts(opts.Tooltip{Show: opts.Bool(true)}),
	)

	var residualData []opts.ScatterData
	for i := 0; i < len(result.Residuals); i++ {
		residualData = append(residualData, opts.ScatterData{
			Value:      []interface{}{result.FittedValues[i], result.Residuals[i]},
			SymbolSize: 5,
		})
	}

	scatter.AddSeries("Residuals", residualData)

	// Add zero line
	minFitted := floats.Min(result.FittedValues)
	maxFitted := floats.Max(result.FittedValues)

	var zeroLine []opts.ScatterData
	zeroLine = append(zeroLine, opts.ScatterData{Value: []interface{}{minFitted, 0}})
	zeroLine = append(zeroLine, opts.ScatterData{Value: []interface{}{maxFitted, 0}})
	scatter.AddSeries("Zero", zeroLine, charts.WithItemStyleOpts(opts.ItemStyle{Color: "red"}))

	return scatter
}
